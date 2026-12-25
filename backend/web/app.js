function createFloatingLayerLifecycle(win = window) {
  const doc=win.document, active=new Set();
  const visible=node=>node?.isConnected && !node.closest('[hidden],[inert]') && (typeof node.checkVisibility!=='function' || node.checkVisibility({visibilityProperty:true,opacityProperty:true,contentVisibilityAuto:true}));
  const closeAll=()=>{for(const entry of [...active])entry.close();};
  function watch(anchor,panel,close) {
    let running=true,frame=0,pointerPath=null;
    const keyboard=anchor.matches(':focus-visible') && anchor.contains(doc.activeElement);
    const inside=(path,node)=>path?.some(target=>target===node || target instanceof win.Node && node.contains(target));
    const stop=()=>{if(!running)return;running=false;win.cancelAnimationFrame(frame);observer.disconnect();active.delete(entry);};
    const entry={close:()=>{if(!running)return;stop();close();},move:event=>{pointerPath=event.composedPath();},outside:event=>{const path=event.composedPath();if(!inside(path,anchor)&&!inside(path,panel))entry.close();}};
    const check=()=>{
      if(!running)return;
      if(!visible(anchor) || !panel.isConnected || keyboard && !anchor.contains(doc.activeElement) && !panel.contains(doc.activeElement) || !keyboard && pointerPath && !inside(pointerPath,anchor) && !inside(pointerPath,panel)){entry.close();return;}
      frame=win.requestAnimationFrame(check);
    };
    const observer=new win.MutationObserver(()=>{if(!visible(anchor))entry.close();});
    observer.observe(doc.documentElement,{subtree:true,childList:true,attributes:true,attributeFilter:['hidden','class','style','inert','open']});
    active.add(entry);frame=win.requestAnimationFrame(check);return stop;
  }
  doc.addEventListener('pointermove',event=>{for(const entry of active)entry.move(event);},{passive:true,capture:true});
  doc.addEventListener('pointerdown',event=>{for(const entry of [...active])entry.outside(event);},true);
  doc.addEventListener('click',event=>{for(const entry of [...active])entry.outside(event);},true);
  doc.addEventListener('pointerout',event=>{if(event.relatedTarget==null)closeAll();},true);
  doc.addEventListener('keydown',event=>{if(event.key==='Escape')closeAll();},true);
  doc.addEventListener('scroll',closeAll,{capture:true,passive:true});
  win.addEventListener('resize',closeAll);
  doc.addEventListener('visibilitychange',()=>{if(doc.visibilityState==='hidden')closeAll();});
  win.addEventListener('blur',closeAll);
  for(const name of ['deep-legends:section','deep-legends:navigate','deep-legends:overview-tab','deep-legends:privacy-changed','deep-legends:tooltip-hide'])win.addEventListener(name,closeAll);
  doc.addEventListener('click',event=>{if(event.target.closest?.('[role="tab"],[data-suite-tab],[data-favorites-page],[data-settings-page],[data-champion-mode],[data-tab]'))closeAll();},true);
  let mmr=null,mmrSequence=0;
  const showMMR=button=>{
    const control=button.closest('.rank-mmr-control'),panel=control?.querySelector('.rank-mmr-popover');if(!panel||mmr?.button===button)return;
    mmr?.close();panel.id ||= `rank-mmr-popover-${++mmrSequence}`;
    control._mmrPanel=panel;doc.body.append(panel);panel.classList.add('is-open');
    const position=()=>{
      const zoom=Number(win.getComputedStyle(doc.documentElement).getPropertyValue('--ui-zoom'))||1,rect=button.getBoundingClientRect();
      panel.style.maxWidth=`${(win.innerWidth-16)/zoom}px`;
      const bounds=panel.getBoundingClientRect(),width=bounds.width,height=bounds.height;
      let left=rect.left;
      if(left+width>win.innerWidth-8)left=win.innerWidth-width-8;
      if(left<8)left=rect.right-width;
      left=Math.max(8,Math.min(left,win.innerWidth-width-8));
      let top=rect.bottom+8;if(top+height>win.innerHeight-8)top=rect.top-height-8;top=Math.max(8,Math.min(top,win.innerHeight-height-8));
      panel.style.left=`${left/zoom}px`;panel.style.top=`${top/zoom}px`;
    };control._mmrPosition=position;position();
    control.classList.add('is-open');button.setAttribute('aria-expanded','true');button.setAttribute('aria-describedby',panel.id);
    let stop;const close=()=>{stop?.();control.classList.remove('is-open');button.setAttribute('aria-expanded','false');button.removeAttribute('aria-describedby');panel.classList.remove('is-open');control.append(panel);control._mmrPosition=null;mmr=null;};
    mmr={button,panel,close};stop=watch(button,panel,close);
  };
  doc.addEventListener('pointerover',event=>{const button=event.target.closest?.('.rank-mmr-trigger');if(button)showMMR(button);});
  doc.addEventListener('focusin',event=>{const button=event.target.closest?.('.rank-mmr-trigger');if(button?.matches(':focus-visible'))showMMR(button);});
  doc.addEventListener('pointerout',event=>{if(mmr && !mmr.button.contains(event.relatedTarget) && !mmr.panel.contains(event.relatedTarget))mmr.close();});
  return {watch,closeAll};
}
window.deepLegendsFloatingLayers=createFloatingLayerLifecycle();


(async () => {
  "use strict";
  if (window.deepLegendsPreferenceStorage?.ready) await window.deepLegendsPreferenceStorage.ready;

  const escapeHTML = window.deepLegendsRuntime.escapeHTML;

  const STATUS_INTERVAL = 60 * 60 * 1000;
  const CLIENT_INSTALLATION_TTL = 30_000;
  // Image watchdog releases tasks that never produce load/error within the configured budget.
  const CARD_IMAGE_STALL_MS = 45_000;
  const CARD_IMAGE_STALL_REPORT_INTERVAL_MS = 10_000;
	const LIVE_UPDATE_STATE_SLICES = Object.freeze({
	  "refresh-started": ["status"],
	  "refresh-failed": ["status"],
	  "snapshot-updated": ["status", "collection", "account", "pools"],
	  "collection-dirty": ["status"],
	  "account-updated": ["account"],
	  "connection-state": [],
	  "friends-updated": ["friends"],
	  "season-progress": ["overview-season"],
 "riot-relay-recovered": ["riot-relay-recovered"],
 "lp-recorded": ["lp-recorded"], "overview-matches": ["overview-matches"],
	  "historical-ranks": ["overview-ranks"],
      "overview-incremental": ["overview-ranks"],
	  "summoner-updated": [],
	});
  const CN_SERVER_MERGE_NOTE = [
    "国服大区合并对照",
    "联盟一区：祖安、皮尔特沃夫、巨神峰、教育网、男爵领域、均衡教派、影流、守望之海",
    "联盟二区：卡拉曼达、暗影岛、征服之海、诺克萨斯、战争学院、雷瑟守备",
    "联盟三区：班德尔城、裁决之地、水晶之痕、钢铁烈阳、皮城警备",
    "联盟四区：比尔吉沃特、弗雷尔卓德、扭曲丛林",
    "联盟五区：德玛西亚、无畏先锋、恕瑞玛、巨龙之巢",
    "艾欧尼亚、黑色玫瑰、峡谷之巅独立运营，未参与合并。",
  ].join("\n");

  const state = {
    status: null,
    section: "overview",
    sectionScroll: Object.create(null),
    favoritesPage: "collection",
    view: "owned",
    items: [],
    query: "",
    qualitySelections: new Set(),
    sort: "acquired",
    descending: true,
    loading: true,
    listError: "",
    controllers: new Map(),
    manualRefreshing: false,
    manualRefreshTimedOut: false,
    collectionRescanInFlight: false,
    collectionEnsureInFlight: false,
    collectionRequestAt: 0,
    collectionRequestAttempt: "",
    skinLoadGeneration: 0,
    renderGeneration: 0,
    poolRenderGeneration: 0,
    statusDelay: STATUS_INTERVAL,
    statusTimer: 0,
    diagnostics: null,
    account: null,
    accountLoaded: false,
    history: [],
    historyLoaded: false,
    pools: [],
    poolsLoaded: false,
    poolItems: [],
    poolView: "owned",
    poolQuery: "",
    poolQuality: "all",
    poolSort: "rarity",
    poolLoading: false,
    poolError: "",
    selectedSkin: null,
    detailItems: [],
    detailKind: "skin",
    destroyed: false,
    eventSource: null,
    liveUpdateTimer: 0,
    liveUpdateSlices: new Set(),
    eventReconnectTimer: 0,
    eventReconnectDelay: 1000,
    detailGeneration: 0,
    detailMediaTimer: 0,
    skinDetailCache: window.deepLegendsRuntime?.createCache({ max: 96, ttl: 600000 }) || new Map(),
    skinDetailPromises: new Map(),
    artworkPrefetchCache: window.deepLegendsRuntime?.createCache({ max: 128, ttl: 600000 }) || new Map(),
    acquisitionAvailable: null,
    acquisitionFallback: false,
    installations: [],
    installationsLoaded: false,
    installationLoadedAt: 0,
    installationLoadPromise: null,
    installationLoadError: "",
    clientLaunchInFlight: "",
    clientLaunched: null,
    officialLoginMessage: "",
    themeTimer: 0,
    showUnownedChromas: true,
    showPrestigeChromas: true,
    chromaCapability: null,
    chromaRenderedItems: [],
    staleSnapshot: false,
    staleSnapshotAt: "",
    renderFrames: new Set(),
    poolRenderFrames: new Set(),
    cardImageObserver: null,
    cardImageJobs: new WeakMap(),
    cardImageJobRegistry: new Set(),
    cardImageObservers: new Map(),
    cardImageHealthTimer: 0,
    lastCardImageStateReportAt: null,
    cardImageQueue: [],
    activeCardImages: 0,
    activePrestigeCardImages: 0,
    cardImageWatchdogs: new WeakMap(),
    lastCardImageStallReportAt: 0,
    hoverVideo: null,
    fullscreenExitInProgress: false,
    detailArtworkMode: "ordinary",
    settingsPage: "appearance",
  };

  // Late-loaded consumers bootstrap from the committed state, without a new pull.
  function readCommittedClientStatus() {
    return state.status || state.clientView ? {...state.status, clientView:state.clientView} : null;
  }
  window.deepLegendsStatusSnapshot = readCommittedClientStatus;

  const el = Object.fromEntries([
    "connection", "connection-avatar", "refresh", "quit", "owned-count", "chroma-count", "pool-count", "remaining-count", "notice",
    "search", "rarity-button", "rarity-menu", "sort", "sort-button", "sort-label", "sort-menu", "sort-direction", "list-meta", "retry-list", "skin-grid", "skin-card-template",
    "pool-source", "setting-theme", "setting-ui-scale", "density-toggle", "account-content", "account-live-state", "diagnostics-content", "copy-diagnostics", "export-diagnostics", "diagnostic-log-meta", "history-content",
    "player-search-region", "player-search-region-label", "player-search-region-menu", "player-search-cn-toggle", "player-search-cn-info", "player-search-cn-options",
    "player-search-follow-client", "player-search-follow-status", "player-search-riot-toggle", "player-search-riot-options", "player-search-riot-follow-client", "player-search-riot-follow-status", "player-search-name", "player-search-tag", "player-search-go", "player-search-clear",
    "refresh-history", "pools-content", "pool-import", "pool-name", "pool-version", "pool-source-input", "pool-file", "pool-import-status",
    "privacy-content", "skin-dialog", "skin-dialog-close", "skin-dialog-image", "skin-dialog-fallback", "skin-dialog-status",
    "skin-dialog-title", "skin-dialog-hero", "skin-dialog-data", "skin-dialog-video", "copy-skin-id", "toast", "client-launchpad", "launcher-list",
    "launchpad-eyebrow", "launchpad-title", "launchpad-description", "official-login-status",
    "sidebar-toggle", "settings-sidebar-toggle", "current-section-title", "topbar-subtitle", "page-intro", "settings-build-identity", "setting-share-directory", "setting-share-directory-change",
    "settings-update-check", "settings-update-feedback",
    "chroma-unowned-control", "show-unowned-chromas", "chroma-prestige-control", "show-prestige-chromas",
    "startup-loading", "startup-loading-title", "startup-loading-copy", "startup-loading-meta", "startup-loading-retry", "app-frame",
    "pool-catalog-panel", "pool-upload-panel", "pool-history-panel", "pool-picker", "pool-search", "pool-quality", "pool-sort", "pool-list-meta", "pool-skin-grid",
    "favorites-collection-panel", "favorites-account-panel", "favorites-pools-panel", "favorites-facade-panel",
    "skin-dialog-art", "skin-dialog-backdrop", "skin-dialog-artwork", "skin-dialog-fullscreen", "skin-dialog-previous", "skin-dialog-next", "app-main", "app-scroll", "back-to-top",
    "setting-riot-key-input", "setting-riot-key-state", "setting-riot-key-reveal", "setting-riot-key-save", "setting-riot-key-clear",
    "setting-proxy-mode", "setting-proxy-url", "setting-proxy-url-wrap", "setting-proxy-save", "setting-proxy-state",
    "update-background", "update-ready-toast", "update-ready-title", "update-ready-copy", "update-ready-later", "update-ready-apply", "update-button", "update-dialog", "update-dialog-title", "update-notes", "update-meta", "update-progress", "update-progress-fill", "update-progress-percent", "update-progress-hint", "update-alert", "update-start", "update-later", "update-cancel", "update-apply", "update-release-link", "update-dialog-close",
  ].map((id) => [camel(id), document.getElementById(id)]));

  const updateUI = { status: null, readyAnnounced: new Set(), seen: preference("update-viewed", ""), announced: "", phase: "None", pending: false, checkPending: false, checkRequestPending: false, statusEventRevision: 0, feedbackTimer: 0 };

  el.grid = el.skinGrid;
  el.template = el.skinCardTemplate;
  el.showUnownedChromas.checked = state.showUnownedChromas;
  el.showPrestigeChromas.checked = state.showPrestigeChromas;

  el.sectionTabs = [...document.querySelectorAll("[data-section]")];
  el.sectionPanels = [...document.querySelectorAll("main > [role='tabpanel'], main > [data-standalone-page]")];
  el.viewTabs = [...document.querySelectorAll("#favorites-collection-panel [data-view]")];
  el.favoritesTabs = [...document.querySelectorAll("[data-favorites-page]")];
  el.poolPageTabs = [...document.querySelectorAll("[data-pool-page]")];
  el.poolViewTabs = [...document.querySelectorAll("[data-pool-view]")];
  el.settingsTabs = [...document.querySelectorAll("[data-settings-page]")];
  el.settingsPanels = [...document.querySelectorAll(".settings-subpanel")];

  function camel(value) { return value.replace(/-([a-z])/g, (_, letter) => letter.toUpperCase()); }
  function preference(key, fallback) { try { return (globalThis.deepLegendsPreferenceStorage || localStorage).getItem(`lol-loot-${key}`) ?? fallback; } catch (_) { return fallback; } }
  function savePreference(key, value) { try { (globalThis.deepLegendsPreferenceStorage || localStorage).setItem(`lol-loot-${key}`, String(value)); } catch (_) {} }

	const nativeSelectSearchThreshold = 20;

	function normalizeNativeSelectSearch(value) {
	  return String(value || "").normalize("NFKC").toLocaleLowerCase("zh-CN").replace(/[\s\p{P}\p{S}]+/gu, "");
	}

	function nativeSelectFuzzySubsequence(query, value) {
	  if (query.length < 3 || value.length > Math.max(48, query.length * 8)) return false;
	  let index = 0;
	  for (const character of value) if (character === query[index]) index += 1;
	  return index === query.length;
	}

	function nativeSelectSearchScore(query, value) {
	  if (!query || !value) return 0;
	  if (value === query) return 100;
	  if (value.startsWith(query)) return 80 - Math.min(20, value.length - query.length);
	  const index = value.indexOf(query);
	  if (index >= 0) return 60 - Math.min(20, index);
	  return nativeSelectFuzzySubsequence(query, value) ? 10 : 0;
	}

	function ensureNativeSelectSearch(root, enabled) {
	  const menu = root.querySelector("[data-app-select-menu]");
	  const optionsRoot = root.querySelector("[data-app-select-options]");
	  const current = root.querySelector("[data-app-select-search]");
	  if (!enabled) {
		current?.remove();
		root.classList.remove("has-search");
		return;
	  }
	  if (!current) {
		const label = document.createElement("label");
		label.className = "app-select-search";
		label.dataset.appSelectSearch = "";
		label.innerHTML = '<svg class="app-select-search-icon" viewBox="0 0 24 24" aria-hidden="true"><circle cx="11" cy="11" r="6"></circle><path d="m16 16 4 4"></path></svg><span class="sr-only">搜索选项</span><input type="search" placeholder="搜索中文、拼音、英文、缩写或外号" autocomplete="off" data-app-select-search-input>';
		menu.insertBefore(label, optionsRoot);
	  }
	  root.classList.add("has-search");
	}

	function filterNativeSelectMenu(root, value) {
	  const query = normalizeNativeSelectSearch(value);
	  const buttons = [...root.querySelectorAll('[role="menuitemradio"]')];
	  const scored = buttons.map((button, order) => {
		const label = button.querySelector("span")?.textContent?.trim() || "";
		let score = query ? nativeSelectSearchScore(query, normalizeNativeSelectSearch(label)) : 1;
		if (query) {
		  const exportedScore = Number(window.deepLegendsChampionSearch?.scoreOption?.(value, button.dataset.nativeSelectValue, label)) || 0;
		  score = Math.max(score, exportedScore);
		}
		return { button, order, score };
	  });
	  const bestScore = Math.max(0, ...scored.map((entry) => entry.score));
	  let visible = 0;
	  scored.forEach(({ button, order, score }) => {
		button.hidden = Boolean(query) && (score <= 0 || (bestScore === 100 && score !== 100));
		button.style.order = String(query ? (100 - score) * 1000 + order : order);
		if (!button.hidden) visible += 1;
	  });
	  const empty = root.querySelector("[data-app-select-empty]");
	  if (empty) empty.hidden = !query || visible > 0;
	}

	function resetNativeSelectSearch(root) {
	  const input = root?.querySelector("[data-app-select-search-input]");
	  if (input) input.value = "";
	  if (root) filterNativeSelectMenu(root, "");
	}

	function nativeSelectOptionsSignature(options) {
	  return JSON.stringify(options.map((option) => [option.value, option.textContent.trim(), option.disabled]));
	}

	function syncNativeSelectMenu(select) {
	  const root = select?._appSelectRoot;
	  if (!root) return;
	  const trigger = root.querySelector("[data-app-select-trigger]");
	  const optionsRoot = root.querySelector("[data-app-select-options]");
	  const options = [...select.options];
	  const selected = options.find((option) => option.value === select.value) || options[0];
	  trigger.disabled = select.disabled;
	  trigger.querySelector("span").textContent = selected?.textContent?.trim() || select.getAttribute("aria-label") || "请选择";
	  ensureNativeSelectSearch(root, options.length > nativeSelectSearchThreshold);
	  const signature = nativeSelectOptionsSignature(options);
	  const buttons = [...optionsRoot.querySelectorAll('[role="menuitemradio"]')];
	  if (root._nativeSelectOptionsSignature !== signature || buttons.length !== options.length) {
		optionsRoot.innerHTML = options.map((option) => `<button type="button" role="menuitemradio" aria-checked="${option === selected}" data-native-select-value="${escapeHTML(option.value)}" ${option.disabled ? "disabled" : ""}><span>${escapeHTML(option.textContent.trim())}</span><span class="app-select-check" aria-hidden="true">✓</span></button>`).join("");
		root._nativeSelectOptionsSignature = signature;
		filterNativeSelectMenu(root, root.querySelector("[data-app-select-search-input]")?.value || "");
		return;
	  }
	  buttons.forEach((button, index) => button.setAttribute("aria-checked", String(options[index] === selected)));
	}

	function closeNativeSelectMenu(root, restoreFocus = false) {
	  const trigger = root?.querySelector("[data-app-select-trigger]");
	  const menu = root?.querySelector("[data-app-select-menu]");
	  if (!trigger || !menu) return;
	  resetNativeSelectSearch(root);
	  trigger.setAttribute("aria-expanded", "false");
	  menu.hidden = true;
	  if (restoreFocus) trigger.focus();
	}

	function enhanceNativeSelect(select) {
	  if (!(select instanceof HTMLSelectElement) || select._appSelectRoot) return;
	  const label = select.closest(".select-wrap");
	  if (!label) return;
	  const root = document.createElement("div");
	  root.className = "app-select native-select-menu";
	  root.innerHTML = `<button class="app-select-trigger" type="button" aria-haspopup="menu" aria-expanded="false" data-app-select-trigger><span></span></button><div class="app-select-menu" role="menu" data-app-select-menu hidden><div class="app-select-options" data-app-select-options></div><div class="app-select-empty" data-app-select-empty hidden>没有匹配项</div></div>`;
	  select.classList.add("sr-only");
	  select.tabIndex = -1;
	  select.setAttribute("aria-hidden", "true");
	  label.append(root);
	  select._appSelectRoot = root;
	  root._nativeSelect = select;
	  syncNativeSelectMenu(select);
	  const trigger = root.querySelector("[data-app-select-trigger]");
	  const menu = root.querySelector("[data-app-select-menu]");
	  const open = (focus = "selected") => {
		for (const other of document.querySelectorAll('.native-select-menu [data-app-select-trigger][aria-expanded="true"]')) closeNativeSelectMenu(other.closest(".native-select-menu"));
		syncNativeSelectMenu(select);
		trigger.setAttribute("aria-expanded", "true");
		menu.hidden = false;
		const options = [...menu.querySelectorAll('[role="menuitemradio"]:not(:disabled):not([hidden])')];
		const selected = options.find((option) => option.getAttribute("aria-checked") === "true") || options[focus === "last" ? options.length - 1 : 0];
		const optionsRoot = root.querySelector("[data-app-select-options]");
		const pageScrollRoot = document.querySelector(".app-scroll");
		const pageScrollTop = pageScrollRoot?.scrollTop;
		const pageScrollLeft = pageScrollRoot?.scrollLeft;
		if (selected) {
			// Large lists such as the champion picker should open at the current value.
			optionsRoot.scrollTop = Math.max(0, selected.offsetTop - optionsRoot.offsetTop - (optionsRoot.clientHeight - selected.offsetHeight) / 2);
			selected.scrollIntoView?.({ block: "nearest" });
		}
		if (pageScrollRoot && pageScrollTop != null && pageScrollLeft != null) {
			pageScrollRoot.scrollTop = pageScrollTop;
			pageScrollRoot.scrollLeft = pageScrollLeft;
		}
		const search = root.querySelector("[data-app-select-search-input]");
		if (search) search.focus({ preventScroll: true });
		else selected?.focus();
	  };
	  trigger.addEventListener("click", () => trigger.getAttribute("aria-expanded") === "true" ? closeNativeSelectMenu(root) : open());
	  trigger.addEventListener("keydown", (event) => {
		if (!["ArrowDown", "ArrowUp", "Home", "End"].includes(event.key)) return;
		event.preventDefault();
		open(event.key === "ArrowUp" || event.key === "End" ? "last" : "first");
	  });
	  menu.addEventListener("click", (event) => {
		const option = event.target.closest("[data-native-select-value]");
		if (!option || option.disabled) return;
		select.value = option.dataset.nativeSelectValue;
		select.dispatchEvent(new Event("change", { bubbles: true }));
		syncNativeSelectMenu(select);
		closeNativeSelectMenu(root, true);
	  });
	  menu.addEventListener("keydown", (event) => {
		const options = [...menu.querySelectorAll('[role="menuitemradio"]:not(:disabled):not([hidden])')];
		const index = options.indexOf(document.activeElement);
		if (event.key === "Escape" || event.key === "Tab") { closeNativeSelectMenu(root, event.key === "Escape"); return; }
		if (event.target.matches("[data-app-select-search-input]")) {
		  if (!["ArrowDown", "ArrowUp", "Home", "End"].includes(event.key)) return;
		  event.preventDefault();
		  options[event.key === "ArrowUp" || event.key === "End" ? options.length - 1 : 0]?.focus();
		  return;
		}
		if (event.key === "Enter" || event.key === " ") { event.preventDefault(); document.activeElement?.click(); return; }
		if (!["ArrowDown", "ArrowUp", "Home", "End"].includes(event.key)) return;
		event.preventDefault();
		const next = event.key === "Home" ? 0 : event.key === "End" ? options.length - 1 : (index + (event.key === "ArrowDown" ? 1 : -1) + options.length) % options.length;
		options[next]?.focus();
	  });
	  menu.addEventListener("input", (event) => {
		if (event.target.matches("[data-app-select-search-input]") && !event.isComposing) filterNativeSelectMenu(root, event.target.value);
	  });
	  menu.addEventListener("compositionend", (event) => {
		if (event.target.matches("[data-app-select-search-input]")) filterNativeSelectMenu(root, event.target.value);
	  });
	  select.addEventListener("change", () => syncNativeSelectMenu(select));
	  new MutationObserver(() => syncNativeSelectMenu(select)).observe(select, { childList: true, subtree: true, attributes: true });
	}

	function enhanceNativeSelects(container = document) {
	  for (const select of container.querySelectorAll?.(".select-wrap > select") || []) enhanceNativeSelect(select);
	}

	window.deepLegendsSelects = { enhance: enhanceNativeSelects, sync: syncNativeSelectMenu };
	enhanceNativeSelects();
	requestAnimationFrame(() => {
	  for (const select of document.querySelectorAll(".select-wrap > select")) syncNativeSelectMenu(select);
	});
	new MutationObserver((entries) => {
	  for (const entry of entries) for (const node of entry.addedNodes) if (node.nodeType === Node.ELEMENT_NODE) enhanceNativeSelects(node.matches?.(".select-wrap") ? node.parentElement : node);
	}).observe(document.body, { childList: true, subtree: true });
	document.addEventListener("pointerdown", (event) => {
	  if (event.target.closest(".native-select-menu")) return;
	  for (const trigger of document.querySelectorAll('.native-select-menu [data-app-select-trigger][aria-expanded="true"]')) closeNativeSelectMenu(trigger.closest(".native-select-menu"));
	});

  async function api(path, options = {}, requestKey = path, timeout = 10000) {
    const startedAt = Date.now();
    let httpStatus = 0, errorKind = "none";
    const previous = state.controllers.get(requestKey);
    if (previous) previous.abort();
    const controller = new AbortController();
    state.controllers.set(requestKey, controller);
    let timedOut = false;
    const timer = setTimeout(() => { timedOut = true; controller.abort(); }, timeout);
    try {
      const headers = new Headers(options.headers || {});
      headers.set("Accept", "application/json");
      if (options.body && !headers.has("Content-Type")) headers.set("Content-Type", "application/json");
      const response = await fetch(path, { ...options, headers, signal: controller.signal });
      httpStatus = response.status;
      if (!response.ok) {
        if (response.status === 401) throw new Error("页面会话已过期，刷新页面即可重新连接");
        const message = (await response.text()).trim();
        const error = new Error(message || `本地服务返回 HTTP ${response.status}`);
        error.status = response.status;
        throw error;
      }
      const payload = response.status === 202 || response.status === 204 ? null : await response.json();
      if (controller.signal.aborted || state.controllers.get(requestKey) !== controller || state.destroyed) {
        const cancelled = new Error("请求已取消");
        cancelled.name = "RequestCancelled";
        throw cancelled;
      }
      return payload;
    } catch (error) {
      errorKind = timedOut ? "timeout" : error.name === "AbortError" || error.name === "RequestCancelled" ? "canceled" : httpStatus >= 400 ? "http" : httpStatus ? "decode" : "network";
      if (state.controllers.get(requestKey) !== controller || state.destroyed) {
        const cancelled = new Error("请求已取消");
        cancelled.name = "RequestCancelled";
        throw cancelled;
      }
      if (timedOut) throw new Error("本地请求超时，请重试");
      if (error.name === "AbortError") {
        const cancelled = new Error("请求已取消");
        cancelled.name = "RequestCancelled";
        throw cancelled;
      }
      throw error;
    } finally {
      clearTimeout(timer);
      if (state.controllers.get(requestKey) === controller) state.controllers.delete(requestKey);
      if (!window.deepLegendsPerformance?.requestMetricsInstalled && !path.startsWith("/api/diagnostics/")) {
        const completedAt=Date.now();
        const endpoint=path==="/api/status"?"status":path.startsWith("/api/gameplay/")?"gameplay":path.startsWith("/api/champions/")?"champions":/^\/api\/(skins|collection)(\/|\?|$)/.test(path)?"collection":"other";
        window.reportFlowDiagnostic?.("local_request_client","complete",{endpoint,startedAt,completedAt,durationMs:completedAt-startedAt,httpStatus,errorKind});
      }
    }
  }

  function scheduleStatus() {
    clearTimeout(state.statusTimer);
    if (document.hidden || state.destroyed || state.backendExited) return;
    state.statusTimer = setTimeout(() => refreshStatus(false), state.statusDelay);
  }

  async function refreshStatus(loadItems = false) {
    if (state.destroyed || state.backendExited) return;
    clearTimeout(state.statusTimer);
    let statusReceived = false;
    const token = state.statusRequestToken = Number(state.statusRequestToken || 0) + 1;
    try {
      const previous = state.status;
      const nextStatus = await api("/api/status", {}, "status", 8000);
      if (token !== state.statusRequestToken || state.destroyed || state.backendExited) return;
      statusReceived = true;
      syncCollectionSession(nextStatus);
      state.status = nextStatus;
      state.statusFailures = 0;
      window.deepLegendsStatusRecovery?.(false);
	  // A changed lastAttempt means the accepted scan started; it is not proof that
	  // the scan finished. Keep the gate until a clean snapshot arrives or the
	  // bounded recovery timeout expires, otherwise every status event can enqueue
	  // the same collection rescan again.
	  if (!state.status.connected || (!state.status.syncing && ((state.status.snapshotReady && !state.status.collectionDirty) || Date.now() - state.collectionRequestAt > 30000))) {
        state.collectionRescanInFlight = false;
        state.collectionEnsureInFlight = false;
      }
	  if (!state.status.connected) clearDisconnectedClientState();
      state.statusDelay = STATUS_INTERVAL;
	  const changed = !previous || previous.lastSync !== state.status.lastSync || previous.collectionAccount !== state.status.collectionAccount || previous.lastAttempt !== state.status.lastAttempt || previous.calculationOK !== state.status.calculationOK || previous.poolId !== state.status.poolId || previous.connected !== state.status.connected || previous.clientRegion !== state.status.clientRegion || previous.serverId !== state.status.serverId || previous.identityReady !== state.status.identityReady || previous.snapshotReady !== state.status.snapshotReady || previous.snapshotRetryCount !== state.status.snapshotRetryCount || previous.snapshotRetryExhausted !== state.status.snapshotRetryExhausted || previous.snapshotFallback !== state.status.snapshotFallback || previous.collectionDirty !== state.status.collectionDirty;
      if (changed) {
        if (!(state.section === "favorites" && state.favoritesPage === "account")) state.accountLoaded = false;
        if (!(state.section === "favorites" && state.favoritesPage === "pools")) {
          state.historyLoaded = false;
          state.poolsLoaded = false;
        }
      }
      updateReadingOverlay();
	  const installationsPromise = !state.status.connected && (!previous || previous.connected || !state.installationsLoaded) ? loadClientInstallations() : null;
	  renderStatus();
      if (installationsPromise) await installationsPromise;
	  if (state.section === "favorites" && state.favoritesPage === "collection") {
        if (!state.status.snapshotReady) void ensureCollection();
        else triggerCollectionRescanIfDirty();
      }
      // Scan start/dirty/status messages do not change the collection payload.
      const snapshotChanged = !previous || previous.lastSync !== state.status.lastSync || previous.collectionAccount !== state.status.collectionAccount || previous.poolId !== state.status.poolId || previous.connected !== state.status.connected || previous.clientRegion !== state.status.clientRegion || previous.serverId !== state.status.serverId || previous.snapshotReady !== state.status.snapshotReady || previous.snapshotFallback !== state.status.snapshotFallback;
      if (loadItems || snapshotChanged) {
        state.skinsCache?.clear();
        if (state.section === "favorites" && state.favoritesPage === "collection") await loadSkins(loadItems);
      }
      if (state.section === "favorites" && state.favoritesPage === "account" && (loadItems || changed)) await loadAccount();
      if (state.section === "favorites" && state.favoritesPage === "pools" && (loadItems || changed)) await loadPools();
      updateReadingOverlay();
    } catch (error) {
      if (token !== state.statusRequestToken || error.name === "RequestCancelled" || state.destroyed || state.backendExited) return;
      if (statusReceived) {
        reportStatusRenderFailed(error, "refreshStatus");
        return;
      }
      state.statusFailures = Number(state.statusFailures || 0) + 1;
      state.statusDelay = Math.min(10000, state.statusFailures * 1000);
      window.deepLegendsStatusRecovery?.(true);
    } finally {
      if (token === state.statusRequestToken) scheduleStatus();
    }
  }

  function reportStatusRenderFailed(error, fallbackFunction = "refreshStatus") {
    const types = ["Error", "TypeError", "ReferenceError", "RangeError", "SyntaxError", "URIError", "EvalError", "AggregateError"];
    const functions = ["refreshStatus", "renderStatus", "renderLaunchpad", "acceptClientView", "renderClientConnection", "updateReadingOverlay", "renderNotice", "updateWorkspaceAvailability", "renderUpdateStatus", "loadClientInstallations", "loadSkins", "loadAccount", "loadPools"];
    const errorType = types.includes(error?.name) ? error.name : "Error";
    // Only fixed function names may leave this process, never the stack,
    // message, file location or arbitrary error name.
    const frames = String(error?.stack || "").matchAll(/\bat (?:[A-Za-z0-9_]+\.)?([A-Za-z0-9_]+)\b/g);
    let functionName = functions.includes(fallbackFunction) ? fallbackFunction : "other";
    for (const frame of frames) if (functions.includes(frame[1])) { functionName = frame[1]; break; }
    try { window.reportFlowDiagnostic?.("status_render_failed", "failed", { errorType, functionName }); } catch (_) {}
  }

	function clearDisconnectedClientState() {
      if (state.status) Object.assign(state.status, {snapshotReady:false, snapshotFallback:false, calculationOK:false, ownedCount:null, chromaOwnedCount:null, remainingCount:null, collectionDirty:false, syncing:false});
      state.accountRequestSeq = (state.accountRequestSeq || 0) + 1;
      state.poolsRequestSeq = (state.poolsRequestSeq || 0) + 1;
      state.poolCatalogRequestSeq = (state.poolCatalogRequestSeq || 0) + 1;
      delete el.accountContent._accountMarkup;
      delete el.poolsContent._poolsMarkup;
      delete el.poolPicker._poolsSignature;
      state.skinLoadGeneration = Number(state.skinLoadGeneration || 0) + 1;
      for (const key of ["skins", "account", "pools", "pool-catalog", "history"]) state.controllers.get(key)?.abort();
      state.loading = false;
	  state.account = null;
	  state.accountLoaded = false;
	  state.history = [];
	  state.historyLoaded = false;
	  state.pools = [];
	  state.poolsLoaded = false;
	  state.poolItems = [];
	  state.poolCatalogLoaded = false;
	  state.skinsCache?.clear();
	  state.items = [];
	  state.staleSnapshot = false;
	  state.staleSnapshotAt = "";
	}

  function snapshotRetryText(data) {
    const count = Number(data?.snapshotRetryCount || 0);
    if (!count) return data?.snapshotRetryExhausted ? "将每 60 秒继续尝试" : "";
    const elapsed = Math.max(0, Number(data?.snapshotRetryElapsedMs || 0));
    const seconds = Math.max(1, Math.round(elapsed / 1000));
    const duration = seconds >= 60 ? `${Math.floor(seconds / 60)} 分 ${seconds % 60} 秒` : `${seconds} 秒`;
    return `已重试 ${count} 次，耗时 ${duration}，${data?.snapshotRetryExhausted ? "将每 60 秒继续尝试" : "稍后自动重试"}`;
  }

  // Client discovery never blocks the application. Authorization owns inert.
  function updateReadingOverlay() {
    el.startupLoading.hidden = true;
  }

  function showReadingOverlay() {
    updateReadingOverlay();
  }

  function hideReadingOverlay() {
    updateReadingOverlay();
  }

  async function retrySummonerIdentity() {
    if (state.identityRetryInFlight || Date.now() - (state.identityRetryAt ?? -Infinity) < 1000) return;
    state.identityRetryAt = Date.now();
    state.identityRetryInFlight = true;
    try {
      await api("/api/identity/refresh?source=overlay_retry", { method: "POST" }, "identity-retry", 8000);
    } catch (error) {
      if (error.name !== "RequestCancelled") showToast(`召唤师信息读取失败：${error.message}`);
    } finally { state.identityRetryInFlight = false; }
  }

  function applySkinsPayload(items, capability, stale = false, capturedAt = "") {
    state.items = items;
    const fresh=window.deepLegendsCollectionNewItems;
    fresh?.setAccount(state.status);if(!stale && state.status?.snapshotReady)fresh?.update(state.view==='chromas'?'chromas':'skins',items);
    state.staleSnapshot = Boolean(stale);
    state.staleSnapshotAt = capturedAt || "";
    state.chromaCapability = state.view === "chromas" ? capability || null : state.chromaCapability;
    state.acquisitionAvailable = state.items.some((skin) => acquisitionTime(skin) !== null);
    state.acquisitionFallback = state.sort === "acquired" && !state.acquisitionAvailable;
    if (state.acquisitionFallback) state.sort = state.view === "all" ? "mastery" : "name";
    configureSortControls();
  }

  async function ensureCollection() {
    if (state.collectionWaitingForConnection || state.collectionEnsureInFlight || state.collectionRescanInFlight || state.status?.syncing || !state.status?.connected || state.status?.snapshotReady) return;
    state.collectionEnsureInFlight = true;
    const connectionGeneration = Number(state.clientView?.generation || 0);
    state.collectionRequestAt = Date.now();
    state.collectionRequestAttempt = state.status.lastAttempt;
    try {
      await api("/api/collection/ensure?source=ensure", { method: "POST" }, "collection-ensure", 8000);
    } catch (error) {
      state.collectionEnsureInFlight = false;
      if (error.status === 409 && !state.destroyed) {
        state.collectionWaitingForConnection = true;
        state.collectionWaitingGeneration = connectionGeneration;
        state.listError = "";
        renderItems();
        retryCollectionAfterConnection(state.clientView);
      } else if (error.name !== "RequestCancelled" && !state.destroyed) {
        state.listError = error.message || "收藏读取未启动";
        renderItems();
      }
    }
  }

  function retryCollectionAfterConnection(view) {
    if (view?.state === "ready" && state.collectionWaitingForConnection && view.generation > state.collectionWaitingGeneration) {
      state.collectionWaitingForConnection = false;
      state.collectionEnsureInFlight = false;
      renderItems();
      void ensureCollection();
    }
  }

  function syncCollectionSession(data) {
    if(typeof window!=="undefined")window.deepLegendsCollectionNewItems?.setAccount(data);
    const scope=[data?.clientRegion,data?.serverId,data?.collectionAccount].join("|");
    if(data?.collectionAccount != null && (state.collectionAccount!==data.collectionAccount || state.collectionScope!==scope)) {
      state.collectionScope=scope;
      state.collectionAccount=data.collectionAccount;
      state.skinLoadGeneration=Number(state.skinLoadGeneration || 0)+1;
      state.accountRequestSeq=Number(state.accountRequestSeq || 0)+1;
      state.renderGeneration=Number(state.renderGeneration || 0)+1;
      state.skinsCache?.clear();state.items=[];state.accountLoaded=false;state.collectionRenderPending=true;
      if(typeof el!=='undefined'){if(el.grid)delete el.grid._collectionRenderKey;if(el.accountContent)delete el.accountContent._accountMarkup;}
    }
    if(data?.clientSessionEpoch == null)return;
    if(state.collectionSessionEpoch!==data.clientSessionEpoch) {
      state.collectionSessionEpoch=data.clientSessionEpoch;
      state.collectionRequestAt=0;state.collectionRequestAttempt='';
      state.collectionEnsureInFlight=false;state.collectionRescanInFlight=false;
      state.collectionFailureSignature='';
    }
  }
  function collectionReadFailed(data) {
    syncCollectionSession(data);
    const elapsed=Math.max(Number(data.collectionRefreshElapsedMs || 0),state.collectionRequestAt?Date.now()-state.collectionRequestAt:0);
    const reason=data.lastError?'last_error':Number(data.snapshotRetryCount || 0)>0?'retry_count':elapsed>=15000?'elapsed':'';
    if(reason) {
      const signature=`${data.clientSessionEpoch || 0}:${reason}`;
      if(state.collectionFailureSignature!==signature) {
        state.collectionFailureSignature=signature;
        if(typeof window!=='undefined')window.reportFlowDiagnostic?.('collection_failure_state_shown',reason,{sessionEpoch:Number(data.clientSessionEpoch || 0),failureValue:reason==='elapsed'?elapsed:reason==='retry_count'?Number(data.snapshotRetryCount):0,lastErrorKind:reason==='last_error'?'read_failed':'none',previousSession:false});
      }
    } else state.collectionFailureSignature='';
    return Boolean(reason);
  }

  async function retryCollection() {
    state.collectionEnsureInFlight = false;
    state.collectionRequestAt = Date.now();
    try { await api("/api/refresh?source=collection_retry", { method: "POST" }, "collection-retry", 8000); }
    catch (error) { if (error.name !== "RequestCancelled") showToast(error.message); }
  }

  function collectionRenderSignature(items=state.items) {
    return JSON.stringify([state.view,state.sort,state.descending,state.query,[...(state.qualitySelections || [])],Boolean(state.staleSnapshot),String(state.staleSnapshotAt || ""),state.status?.collectionAccount,items]);
  }
  function collectionIsRendered(signature) {
    return state.renderedSignature===signature && Boolean(el.grid?.querySelector('[data-collection-id]')) && !el.grid.querySelector('.skeleton,.loading,.empty-state');
  }

  function sameCollectionItems(left, right) {
    if (left === right) return true;
    if (!Array.isArray(left) || !Array.isArray(right) || left.length !== right.length) return false;
    for (let index = 0; index < left.length; index++) {
      if (JSON.stringify(left[index]) !== JSON.stringify(right[index])) return false;
    }
    return true;
  }

  async function loadSkins(force = false) {
    const generation = ++state.skinLoadGeneration;
    const collectionAccount=[state.status?.clientRegion,state.status?.serverId,state.status?.collectionAccount].join("|");
    state.listError = "";
    el.retryList.hidden = true;
	  const fallbackAvailable = state.status?.connected && state.status?.snapshotFallback && (state.view === "owned" || state.view === "remaining");
	  if (!state.status?.connected) {
	      state.items = [];
	      state.staleSnapshot = false;
	      state.staleSnapshotAt = "";
	      state.loading = false;
	      state.listError = "";
	      renderItems();
	      return;
	  }
	  if (!state.status?.snapshotReady && !fallbackAvailable) {
	    state.loading = false;
	    if (!state.items.length) renderItems();
	    void ensureCollection();
	    return;
	  }
	    state.skinsCache ||= new Map();
    const cached = force ? null : state.skinsCache.get(state.view);
    if (cached && Date.now() - cached.at < 10 * 60 * 1000) {
      applySkinsPayload(cached.items, cached.capability, cached.stale, cached.capturedAt);
      state.collectionRenderPending = false;
      state.loading = false;
      renderItems();
      return;
    }
    // Keep mounted cards for identical refreshes; redraw connection placeholders.
    const keepVisible = collectionIsRendered(collectionRenderSignature());
    state.loading = !keepVisible;
    if (state.loading) renderItems();
    let shouldRender = !keepVisible;
    try {
      const endpoint = state.view === "chromas" ? "/api/chromas" : `/api/skins?view=${encodeURIComponent(state.view)}`;
      const payload = await api(endpoint, {}, "skins", 15000);
      if (generation !== state.skinLoadGeneration || collectionAccount!==[state.status?.clientRegion,state.status?.serverId,state.status?.collectionAccount].join("|") || state.destroyed) return;
      const items = Array.isArray(payload.items) ? payload.items : [];
      const sameStaleContext = Boolean(state.staleSnapshot) === Boolean(payload.stale)
        && (!payload.stale || String(state.staleSnapshotAt || "") === String(payload.capturedAt || ""));
      const unchanged = !force && collectionIsRendered(collectionRenderSignature(items)) && keepVisible && !state.collectionRenderPending && sameCollectionItems(state.items, items) && sameStaleContext;
      window.reportFlowDiagnostic?.("collection_render_client", unchanged ? "unchanged-suppressed" : "updated", {
        view: state.view, force: Boolean(force), itemCount: items.length, keptVisible: keepVisible,
      });
      applySkinsPayload(items, payload.capability || null, payload.stale, payload.capturedAt);
      state.skinsCache.set(state.view, { items, capability: payload.capability || null, stale: Boolean(payload.stale), capturedAt: payload.capturedAt || "", at: Date.now() });
      shouldRender ||= !unchanged;
    } catch (error) {
      if (generation !== state.skinLoadGeneration || collectionAccount!==[state.status?.clientRegion,state.status?.serverId,state.status?.collectionAccount].join("|") || error.name === "RequestCancelled" || state.destroyed) return;
      // 保留已经渲染的实时/历史列表，避免一次瞬时请求失败把可用内容清空。
      // 只有没有任何旧内容时才进入空态错误页。
      const hadItems = state.items.length > 0;
      if (!hadItems) {
        state.items = [];
        state.staleSnapshot = false;
        state.staleSnapshotAt = "";
        state.listError = error.message;
        shouldRender = true;
      } else {
        state.listError = "";
      }
      el.retryList.hidden = false;
    } finally {
      if (generation !== state.skinLoadGeneration || collectionAccount!==[state.status?.clientRegion,state.status?.serverId,state.status?.collectionAccount].join("|") || state.destroyed) return;
      state.loading = false;
      if (shouldRender) { renderItems(); if(!state.collectionWaitingForConnection)state.collectionRenderPending=false; }
    }
  }

  function setRefreshBusy(busy) {
    const label = busy ? "正在获取" : "重新读取";
    if(state.manualRefreshMetrics && el.refresh.getAttribute("aria-label")!==label)state.manualRefreshMetrics.label_changes++;
    el.refresh.classList.toggle("is-loading", Boolean(busy));
    const text = el.refresh.querySelector('.refresh-icon + span');
    if (text) text.textContent = label;
    el.refresh.setAttribute('aria-label', label);
    el.refresh.dataset.tooltip = label;
  }

  function renderStatus() {
    if (state.backendExited) return;
    acceptClientView(state.status.clientView);
    const data = state.status;
    if (state.clientView && state.clientView.state !== "ready") {
      data.connected = data.identityReady = data.sgpReady = false;
      Object.assign(data, {snapshotReady:false, snapshotFallback:false, calculationOK:false, ownedCount:null, chromaOwnedCount:null, remainingCount:null, collectionDirty:false, syncing:false});
    }
    if(state.manualRefreshing){
      if(state.clientView?.state!=="ready" && (state.clientView || !data.connected))state.manualRefreshRelease?.("released-no-client");
      else if(Date.now()>=state.manualRefreshDeadline)state.manualRefreshRelease?.("released-deadline");
    }
    document.body.classList.remove("is-fatal");
    if (!data.syncing || !data.connected) state.manualRefreshTimedOut = false;
    const refreshBusy = state.manualRefreshing || (data.syncing && !state.manualRefreshTimedOut);
    el.refresh.disabled = refreshBusy;
    setRefreshBusy(refreshBusy);
    data.clientView = state.clientView;
    renderClientConnection();
    renderCollectionCounts(data);
    if (safeHTTPURL(data.poolSource)) el.poolSource.href = data.poolSource; else el.poolSource.removeAttribute("href");
    el.poolSource.textContent = `${data.poolVersion || "当前"} 奖池清单`;
    if (el.settingsBuildIdentity) {
      el.settingsBuildIdentity.innerHTML = `<small>版本</small>${escapeHTML(data.version || "未知")}`;
    }
    renderNotice(data);
    renderLaunchpad();
    updateWorkspaceAvailability(data);
    renderUpdateStatus(data.update);
    window.dispatchEvent(new CustomEvent("deep-legends:status", { detail: data }));
  }

  function renderCollectionCounts(data) {
    el.ownedCount.textContent = data.snapshotReady || data.snapshotFallback ? formatNumber(data.ownedCount) : "—";
    el.chromaCount.textContent = data.snapshotReady ? formatNumber(data.chromaOwnedCount || 0) : "—";
    el.poolCount.textContent = data.poolTotal ? formatNumber(data.poolTotal) : "—";
    el.remainingCount.textContent = data.calculationOK || data.snapshotFallback ? formatNumber(data.remainingCount) : "—";
  }

  function reportClientView(view, action, reason) {
    const signature=[view?.state,view?.generation,action,reason].join('|');
    const seen=state.clientViewDiagnostics ||= new Set();if(seen.has(signature))return;
    seen.add(signature);if(seen.size>32)seen.delete(seen.values().next().value);
    window.reportFlowDiagnostic?.('client_view_client',action,{state:view?.state || 'invalid',generation:Number.isSafeInteger(view?.generation)?view.generation:0,reason});
  }

  function acceptClientView(view) {
    reportClientView(view,'received','frame');
    const invalid=view?.type !== "client-view" || !["ready", "exiting", "no-client"].includes(view.state) || !Number.isSafeInteger(view.generation);
    const previousGeneration=Number(state.clientView?.generation || 0);
    if(invalid || view.generation<=previousGeneration){reportClientView(view,'rejected',invalid?'invalid-frame':view.generation<previousGeneration?'generation-rollback':'duplicate-generation');return false;}
    reportClientView(view,'applied','new-generation');
    const previous = state.clientView;
    state.clientView = view;
    // Legacy business consumers receive the same committed presentation state;
    // this notification never fetches status or decides tab visibility itself.
    if (state.status) state.status = {...state.status, clientView:view, connected:view.state === "ready", identityReady:view.state === "ready", sgpReady:view.sgpReady, clientRegion:view.region || "", serverId:view.serverId || "", summoner:view.summoner || {}};
    if (view.state !== "ready") clearDisconnectedClientState();
    if (state.status) {
      updateWorkspaceAvailability(state.status);
      renderCollectionCounts(state.status);
    }
    renderClientConnection();
    renderLaunchpad();
    window.dispatchEvent(new CustomEvent("deep-legends:client-view", {detail:view}));
    if (state.status) window.dispatchEvent(new CustomEvent("deep-legends:status", {detail:state.status}));
    retryCollectionAfterConnection(view);
    if (state.section === "favorites") queueLiveUpdateSlices(["status"]);
    return true;
  }

  window.addEventListener("deep-legends:privacy-changed",()=>{renderClientConnection();if(state.section==="favorites")renderItems();});
  function renderClientConnection() {
    el.connection.className = "connection";
    const selfReady = state.clientView?.state === "ready";
    const summoner = state.clientView?.summoner || {};
    const masked=window.deepLegendsPrivacy?.masked();
    const name = masked ? window.deepLegendsPrivacy.name(summoner,{context:"identity"}) : summoner.gameName || summoner.displayName || "当前召唤师";
    const tag = !masked && summoner.tagLine ? `#${summoner.tagLine}` : "";
    if (selfReady && summoner.profileIconId && !masked) {
      el.connectionAvatar.hidden = false;
      el.connectionAvatar.setAttribute("data-queued-src", `/api/image?path=${encodeURIComponent(`/lol-game-data/assets/v1/profile-icons/${summoner.profileIconId}.jpg`)}`);
      el.connectionAvatar.onerror = () => { el.connectionAvatar.hidden = true; };
    } else {
      el.connectionAvatar.hidden = true;
      el.connectionAvatar.removeAttribute("data-queued-src");
      el.connectionAvatar.removeAttribute("src");
    }
    if (selfReady) {
      el.connection.classList.add("is-connected");
      el.connection.lastElementChild.textContent = `${name}${tag}`;
    } else {
      el.connection.classList.add("is-error");
      el.connection.lastElementChild.textContent = "未检测到英雄联盟客户端";
    }
    el.connection.dataset.tooltip = el.connection.lastElementChild.textContent;
    el.connection.dataset.tooltipOverflow = ".connection-label";
    el.connection.dataset.tooltipSize = "compact";
  }

  // Disconnected collections and pools show their connection card.
  const workspaceControls = {
    collectionToolbar: document.querySelector(".collection-toolbar"),
    listRow: document.querySelector(".list-row"),
	accountStatus: document.querySelector("#favorites-account-panel .account-status-row"),
    poolHeading: document.querySelector("#favorites-pools-panel > .page-heading"),
    poolTabs: document.querySelector(".pool-primary-tabs"),
    poolToolbar: document.querySelector(".pool-catalog-toolbar"),
    poolFilters: document.querySelector(".pool-filters"),
    poolFooter: document.querySelector(".pool-footer"),
  };

  function updateWorkspaceAvailability(data) {
    const waiting = !data.connected;
    for (const element of Object.values(workspaceControls)) if (element) element.hidden = waiting;
    if (el.poolListMeta) el.poolListMeta.hidden = waiting;
    if (waiting) {
      // 断开时收起清单上传 / 本地历史，只保留奖池目录里的提示卡。
      const catalogTab = el.poolPageTabs.find((tab) => tab.dataset.poolPage === "catalog");
      if (catalogTab && !catalogTab.classList.contains("is-active")) catalogTab.click();
    }
  }

  function renderNotice(data) {
    if (state.section !== "favorites" || state.favoritesPage !== "collection") {
      el.notice.hidden = true;
      return;
    }
    el.notice.hidden = false;
    el.notice.className = "notice";
    if (!data.connected) {
      el.notice.hidden = true;
      return;
    }
    const stale = data.snapshotFallback && !data.snapshotReady;
    if (!data.snapshotReady && !stale && !collectionReadFailed(data)) {
      el.notice.hidden = true;
      return;
    }
    if (!data.calculationOK || stale) {
      el.notice.classList.add("is-warning");
      const issues = data.poolIssues || [];
      const issueRows = issues.slice(0, 100).map((item) => `<li>${escapeHTML(item.name)}：${escapeHTML(item.reason)}</li>`).join("");
      const detail = !data.snapshotReady ? `${stale ? `实时库存暂不可用，当前显示 ${formatDateTime(data.snapshotFallbackAt)} 保存的历史快照（可能不是最新）。` : "正在读取收藏信息。"} ${snapshotRetryText(data)}${data.lastError ? ` 原因：${data.lastError}` : ""}` : `奖池共 ${formatNumber(data.poolTotal)} 款，已经确认 ${formatNumber(data.poolMatched)} 款；数据完整后会自动显示结果。`;
	  el.notice.innerHTML = `<div class="notice-symbol" aria-hidden="true">!</div><div><strong>${data.connected ? (stale ? "显示历史收藏快照" : "部分收藏信息暂时不可用") : "奖池结果暂不可用"}</strong><p>${escapeHTML(detail)}</p>${issues.length ? `<details><summary>查看皮肤池匹配失败条目</summary><ul class="issue-list">${issueRows}</ul></details>` : ""}${data.connected && !data.snapshotReady ? '<button class="text-button retry-inline" type="button">立即重新读取</button>' : ""}</div>`;
	  el.notice.querySelector(".retry-inline")?.addEventListener("click", retryCollection);
      return;
    }
    el.notice.hidden = true;
  }

  function autoScanClientInstallations() {
    if(Date.now()-Number(state.installationScanAt || 0)<30000)return;
    state.installationScanAt=Date.now();void loadClientInstallations(true);
  }
  window.addEventListener('focus',autoScanClientInstallations);
  window.addEventListener('deep-legends:overview-group',event=>{if(event.detail?.group==='kr')autoScanClientInstallations();});

  async function loadClientInstallations(force = false) {
    const render = () => {
      try { renderLaunchpad(); } catch (error) { reportStatusRenderFailed(error, "renderLaunchpad"); }
    };
    const installationTTL = typeof CLIENT_INSTALLATION_TTL === "number" ? CLIENT_INSTALLATION_TTL : 30_000;
    const now = Date.now();
    if (!force && state.installationLoadPromise) return state.installationLoadPromise;
    if (!force && state.installationsLoaded && now - Number(state.installationLoadedAt || 0) < installationTTL) {
      render();
      return;
    }
    state.installationScanAt=now;
    state.installationsLoaded = false;
    state.installationLoadError = "";
    state.officialLoginMessage = "";
    render();
    let promise;
    promise = (async () => {
      try {
        const payload = await api(`/api/client-installations${force ? "?force=1" : ""}`, {}, "client-installations", 8000);
        state.installations = Array.isArray(payload.items) ? payload.items : [];
        state.installationsLoaded = true;
        state.installationLoadedAt = Date.now();
        render();
      } catch (error) {
        if (error.name === "RequestCancelled") return;
        state.installations = [];
        state.installationsLoaded = true;
        state.installationLoadedAt = Date.now();
        state.installationLoadError = error.message || "安装位置检查失败";
        render();
      } finally {
        if (state.installationLoadPromise === promise) state.installationLoadPromise = null;
      }
    })();
    state.installationLoadPromise = promise;
    return promise;
  }

  function renderLaunchpad(view = state.clientView) {
    // Only the current-summoner tab shows the launchpad.
    const selfReady = view?.state === "ready";
    if (selfReady) {
      state.clientLaunchInFlight = "";
      state.clientLaunchPending = {}; state.clientLaunchWaiting = {};
      state.clientLaunched = null;
      state.officialLoginMessage = "";
    }
    const visible = !selfReady && state.section === "overview" && state.overviewTabIsCurrent !== false;
    el.clientLaunchpad.hidden = !visible;
    if (!visible) return;
    if (state.clientLaunched && !state.clientLaunchWaiting?.[state.clientLaunched.id]) {
      state.clientLaunchWaiting ||= {}; state.clientLaunchWaiting[state.clientLaunched.id] = state.clientLaunched;
    }
    state.clientLaunched ||= Object.values(state.clientLaunchWaiting || {})[0] || null;
    const launchedID = ["tcls", "wegame", "riot"].includes(state.clientLaunched?.id) ? state.clientLaunched.id : "";
    const launchedTCLS = launchedID !== "" && launchedID !== "riot";
    el.launchpadEyebrow.textContent = launchedID ? "已启动" : "英雄联盟客户端未登录";
    el.launchpadTitle.textContent = launchedID ? (launchedTCLS ? "正在登录国服客户端" : "正在登录 Riot 客户端") : "选择登录入口";
    el.launchpadDescription.textContent = "";
    el.officialLoginStatus.hidden = false;
    const installationFailed = Boolean(state.installationLoadError);
    if (!state.installationsLoaded) {
      el.officialLoginStatus.textContent = "正在检查英雄联盟客户端安装位置。";
      el.launcherList.hidden = false;
      el.launcherList.innerHTML = '<span class="muted">正在检查 TCLS 与 Riot 客户端…</span>';
      return;
    }
    const foreign=(state.overviewGroup || "players")==="kr";
    const desiredIDs = foreign ? ["riot"] : ["tcls", "wegame"];
    const installations = desiredIDs.map(id => (state.installations || []).find(item => item.id === id && item.available) || { id, name: id === "tcls" ? "国服纯净入口" : id === "wegame" ? "WeGame" : "Riot 客户端", available: false });
    el.officialLoginStatus.textContent = foreign ? "" : installationFailed ? `无法检查客户端安装位置：${state.installationLoadError}` : state.officialLoginMessage || (installations.some(item => item.available) ? "登录并进入大厅后会自动连接。" : "未找到可启动的英雄联盟客户端入口。");
    if (installationFailed && !foreign) {
      el.launcherList.hidden = false;
      el.launcherList.innerHTML = `<div class="empty-state compact"><strong>安装位置检查失败</strong><p>${escapeHTML(state.installationLoadError)}</p><button class="text-button scan-launchers" type="button">重新检查安装位置</button></div>`;
      el.launcherList.querySelector(".scan-launchers")?.addEventListener("click", () => loadClientInstallations(true));
      return;
    }
    el.launcherList.hidden = false;
    el.launcherList.innerHTML = installations.length ? installations.map((item) => {
      const isTCLS = item.id === "tcls";
      const starting = Boolean(state.clientLaunchPending?.[item.id] || state.clientLaunchWaiting?.[item.id] || state.clientLaunchInFlight === item.id || launchedID === item.id);
      const label = starting ? "正在启动…" : isTCLS ? "国服纯净入口" : item.name;
      const description = item.id==="riot" && !item.available ? "本机未安装 Riot 客户端" : isTCLS ? "跳过 WeGame，直连国服客户端" : item.location || item.description || "";
      return `<button${isTCLS ? ' id="official-login"' : ""} class="launcher-card" type="button" data-client-id="${escapeHTML(item.id)}"${starting || !item.available ? " disabled" : ""}><span class="launcher-kind">${escapeHTML(isTCLS ? "L" : item.id === "wegame" ? "W" : "R")}</span><span class="launcher-card-copy"><strong>${escapeHTML(label)}</strong><small data-tooltip="${escapeHTML(description)}" data-tooltip-overflow="self" data-tooltip-size="compact">${escapeHTML(description)}</small></span><span class="launcher-arrow" aria-hidden="true">›</span></button>`;
    }).join("") : "";
    if (!foreign && !installations.some(item => item.available)) {
      el.launcherList.innerHTML += '<button class="text-button scan-launchers" type="button">重新检查安装位置</button>';
      el.launcherList.querySelector(".scan-launchers")?.addEventListener("click", () => loadClientInstallations(true));
    }
    for (const button of el.launcherList.querySelectorAll("[data-client-id]")) {
      button.addEventListener("click", () => button.dataset.clientId === "tcls" ? launchOfficialLogin(button) : launchDetectedClient(button));
    }
  }

  let clientLaunchStatusTimer = 0;
  function updateClientLaunchWaiting(status, now = Date.now()) {
    for(const [id,launch] of Object.entries(state.clientLaunchWaiting || {})) {
      if(status.leagueRunning) {launch.leagueSeen=true;continue;}
      if(launch.leagueSeen)continue;
      if(status.known && status.launchers?.[id]) {launch.seen=true;launch.absentAt=0;}
      else if(status.known && launch.seen && !launch.absentAt)launch.absentAt=now;
      if(!launch.seen && now-launch.at>=20000 || status.known && launch.absentAt && now-launch.absentAt>=3000) {
        delete state.clientLaunchWaiting[id];
        if(state.clientLaunched?.id===id)state.clientLaunched=null;
        state.officialLoginMessage="";
      }
    }
  }
  function monitorClientLaunch() {
    if(clientLaunchStatusTimer || !Object.values(state.clientLaunchWaiting || {}).some(v=>!v.leagueSeen))return;
    clientLaunchStatusTimer=setTimeout(async()=>{
      try {const status=await api("/api/client-launch/status",{},"client-launch-status",2000);updateClientLaunchWaiting(status);}
      catch {updateClientLaunchWaiting({known:false});}
      finally {clientLaunchStatusTimer=0;renderLaunchpad();monitorClientLaunch();}
    },1000);
  }

  async function launchOfficialLogin(button) {
    if (state.clientLaunchPending?.tcls || state.clientLaunchInFlight === "tcls" || button?.disabled) return;
    const set = (inFlight = "", launched = null, msg = "") => { state.clientLaunchInFlight = inFlight; state.clientLaunched = launched; state.officialLoginMessage = msg; renderLaunchpad(); };
    (state.clientLaunchPending ||= {}).tcls = true;
    set("tcls", null, "正在打开国服纯净入口。");
    try {
      const result = await api("/api/client-launch", { method: "POST", body: JSON.stringify({ id: "tcls" }) }, "official-login-launch", 120_000);
      delete state.clientLaunchPending.tcls;
      if (result?.cancelled) return set();
      const launched = { id: "tcls", at: state.lastClientLaunchAt = Date.now() };
      (state.clientLaunchWaiting ||= {}).tcls = launched;
      monitorClientLaunch(); set("", launched);
      showToast("国服客户端已打开"); setTimeout(() => refreshStatus(false), 1200);
    } catch (error) {
      delete state.clientLaunchPending.tcls; set("", null, error.message); showToast(error.message);
    }
  }

  async function launchDetectedClient(button) {
    const id = button?.dataset.clientId || "";
    if (!id || state.clientLaunchPending?.[id] || state.clientLaunchInFlight === id || button.disabled) return;
    const set = (inFlight = "", launched = null, msg = "") => { state.clientLaunchInFlight = inFlight; state.clientLaunched = launched; state.officialLoginMessage = msg; renderLaunchpad(); };
    (state.clientLaunchPending ||= {})[id] = true; set(id);
    try {
      const result = await api("/api/client-launch", { method: "POST", body: JSON.stringify({ id }) }, "client-launch", 120_000);
      delete state.clientLaunchPending[id];
      if (result?.cancelled || result?.alreadyOpen) return set("", null, result?.alreadyOpen ? "Riot 客户端已经打开" : "");
      const launched = { id, at: state.lastClientLaunchAt = Date.now() };
      (state.clientLaunchWaiting ||= {})[id] = launched;
      monitorClientLaunch(); set("", launched);
      showToast("客户端已启动，登录并进入大厅后会自动连接"); setTimeout(() => refreshStatus(false), 3000);
    } catch (error) {
      delete state.clientLaunchPending[id]; set("", null, error.message); showToast(error.message);
    }
  }

  function visibleItems() {
    const query = state.query.trim().toLocaleLowerCase("zh-CN");
    const items = state.items.filter((skin) => {
      const haystack = `${skin.name} ${skin.championName || ""} ${skin.poolName || ""} ${skin.id}`.toLocaleLowerCase("zh-CN");
      return (!query || haystack.includes(query)) && qualitySelectionMatches(skin);
    });
    if (state.view === "chromas") return sortChromaItems(items);
    const qualityGrouping = state.qualitySelections.size > 0 || state.sort === "rarity";
    if (state.view === "all" && !qualityGrouping) return sortCatalogItems(items);
    const direction = state.descending ? -1 : 1;
    items.sort((left, right) => {
      if (state.view === "all" && qualityGrouping) {
        const quality = compareRarity(left, right);
        if (quality) return quality * (state.sort === "rarity" ? (state.descending ? 1 : -1) : 1);
        if (Boolean(left.owned) !== Boolean(right.owned)) return left.owned ? -1 : 1;
        if (left.owned) {
          const acquired = compareAcquisition(left, right, true);
          if (acquired) return acquired;
        }
        const release = releaseTime(left) - releaseTime(right);
        return (state.sort === "rarity" ? release * (state.descending ? 1 : -1) : -release) || localeCompare(left.name, right.name) || Number(left.id) - Number(right.id);
      }
      let result = 0;
      if (state.sort === "acquired") return compareAcquisition(left, right, state.descending);
      else if (state.sort === "name") result = localeCompare(left.name, right.name);
      else if (state.sort === "rarity") result = compareRarity(left, right) || (releaseTime(left) - releaseTime(right)) || Number(left.id) - Number(right.id) || localeCompare(left.name, right.name);
      else if (state.sort === "id") result = Number(left.id) - Number(right.id);
      else result = localeCompare(left.championName || "", right.championName || "") || localeCompare(left.name, right.name);
      return result * (state.sort === "rarity" ? (state.descending ? 1 : -1) : direction);
    });
    return items;
  }

  function sortCatalogItems(items) {
    const groups = new Map();
    for (const skin of items) {
      const key = String(skin.championId || skin.championName || "unknown");
      if (!groups.has(key)) groups.set(key, { name: skin.championName || `英雄 ID ${skin.championId || "—"}`, points: Number(skin.championMasteryPoints || 0), level: Number(skin.championMasteryLevel || 0), newest: 0, skins: [] });
      const group = groups.get(key);
      group.skins.push(skin);
      const acquired = acquisitionTime(skin);
      if (acquired !== null) group.newest = Math.max(group.newest, acquired);
    }
    const ordered = [...groups.values()];
    ordered.sort((left, right) => {
      if (state.sort === "champion") return localeCompare(left.name, right.name);
      if (state.sort === "skinCount") return right.skins.length - left.skins.length || localeCompare(left.name, right.name);
      if (state.sort === "acquired") {
        if (!left.newest && right.newest) return 1;
        if (left.newest && !right.newest) return -1;
        const chronological = state.descending ? right.newest - left.newest : left.newest - right.newest;
        return chronological || localeCompare(left.name, right.name);
      }
      return right.points - left.points || localeCompare(left.name, right.name);
    });
    const output = [];
    for (const group of ordered) {
      group.skins.sort((left, right) => {
        if (Boolean(left.owned) !== Boolean(right.owned)) return left.owned ? -1 : 1;
        if (state.sort === "acquired" && left.owned) {
          return compareAcquisition(left, right, state.descending);
        }
		const quality = compareRarity(left, right);
		if (quality) return quality;
		if (left.owned) {
			const acquired = compareAcquisition(left, right, true);
			if (acquired) return acquired;
		}
		return localeCompare(left.name, right.name) || Number(left.id) - Number(right.id);
      });
      output.push(...group.skins);
    }
    return output;
  }

  function sortChromaItems(items) {
    const siblingCounts = new Map();
    for (const chroma of items) {
      const parentID = Number(chroma.parentSkinId || chroma.id);
      siblingCounts.set(parentID, (siblingCounts.get(parentID) || 0) + 1);
    }
    return items.sort((left, right) => {
      if (Boolean(left.isPrestige) !== Boolean(right.isPrestige)) return left.isPrestige ? -1 : 1;
      if (Boolean(left.owned) !== Boolean(right.owned)) return left.owned ? -1 : 1;
      let result = 0;
      if (state.sort === "acquired") result = compareAcquisition(left, right, state.descending);
      else if (state.sort === "rarity") result = compareRarity(left, right);
      else if (state.sort === "chromaCount") result = (siblingCounts.get(Number(right.parentSkinId || right.id)) || 0) - (siblingCounts.get(Number(left.parentSkinId || left.id)) || 0);
      else result = Number(right.championMasteryPoints || 0) - Number(left.championMasteryPoints || 0);
      if (result) return state.sort === "acquired" ? result : result * (state.descending ? 1 : -1);
      return localeCompare(left.championName || "", right.championName || "") || Number(left.parentSkinId || 0) - Number(right.parentSkinId || 0) || Number(left.id) - Number(right.id);
    });
  }

  function acquisitionTime(skin) {
    const value = Date.parse(skin?.acquiredAt || "");
    return Number.isFinite(value) ? value : null;
  }

  function compareAcquisition(left, right, descending) {
    const leftTime = acquisitionTime(left);
    const rightTime = acquisitionTime(right);
    if (leftTime === null && rightTime === null) return localeCompare(left.name, right.name) || Number(left.id) - Number(right.id);
    if (leftTime === null) return 1;
    if (rightTime === null) return -1;
    const chronological = descending ? rightTime - leftTime : leftTime - rightTime;
    return chronological || localeCompare(left.name, right.name) || Number(left.id) - Number(right.id);
  }

  // Build summary text and themed numbers with DOM nodes.
  function renderListMeta(...segments) {
    const nodes = [];
    const push = (segment) => {
      if (segment === null || segment === undefined || segment === false || segment === "") return;
      if (Array.isArray(segment)) { for (const item of segment) push(item); return; }
      if (typeof segment === "number") {
        const value = document.createElement("b");
        value.className = "list-meta-number";
        value.textContent = formatNumber(segment);
        nodes.push(value);
        return;
      }
      nodes.push(document.createTextNode(String(segment)));
    };
    for (const segment of segments) push(segment);
    el.listMeta.replaceChildren(...nodes);
  }

  function renderItems() {
    cancelRenderFrames();
    const generation = ++state.renderGeneration;
    if (state.section !== "favorites" || state.favoritesPage !== "collection") return;
    if (state.collectionWaitingForConnection) {
      cancelDeferredImages(el.grid);stopHoverVideo();
      state.collectionRenderPending = true;
      el.listMeta.textContent = "客户端连接中";
      el.grid.innerHTML = '<div class="empty-state"><strong>客户端连接中</strong></div>';
      return;
    }
    el.grid.classList.remove("is-sparse");
    el.grid.style.removeProperty("--sparse-columns");
    el.grid.style.removeProperty("--sparse-max-width");
    el.grid.setAttribute("aria-busy", String(state.loading));
    el.grid.classList.toggle("hide-unowned", state.view === "chromas" && !state.showUnownedChromas);
    el.grid.classList.toggle("hide-prestige", state.view === "chromas" && !state.showPrestigeChromas);
    const qualityGrouping = state.qualitySelections.size > 0 || state.sort === "rarity";
    el.grid.classList.toggle("is-grouped", (state.view === "all" || state.view === "chromas" || qualityGrouping) && !state.listError);
    if (state.loading && !(state.status?.connected && !state.status?.snapshotReady && collectionReadFailed(state.status))) {
      cancelDeferredImages(el.grid);stopHoverVideo();
      el.grid.innerHTML = renderCollectionSkeleton();
      el.listMeta.textContent = state.status?.connected && !state.status?.snapshotReady ? "正在读取收藏" : "正在整理皮肤…";
      return;
    }
	if (state.status?.connected && !state.status?.snapshotReady && !state.staleSnapshot) {
	  el.listMeta.textContent = "正在读取收藏";
	  if (!collectionReadFailed(state.status)) {
	    el.grid.innerHTML = renderCollectionSkeleton();
	  } else {
	    el.grid.innerHTML = `<div class="empty-state"><strong>收藏信息读取失败</strong>${state.status.lastError ? `<p>${escapeHTML(state.status.lastError)}</p>` : ""}<div class="empty-actions"><button class="text-button refresh-inline" type="button">立即重新读取</button></div></div>`;
	    el.grid.querySelector(".refresh-inline")?.addEventListener("click", retryCollection);
	  }
	  return;
	}
    if (state.listError) {
      cancelDeferredImages(el.grid);stopHoverVideo();
      el.listMeta.textContent = "读取列表失败";
      el.grid.innerHTML = `<div class="empty-state"><strong>列表读取失败</strong><p>${escapeHTML(state.listError)}</p><button class="text-button retry-inline" type="button">重新读取列表</button></div>`;
      el.grid.querySelector(".retry-inline")?.addEventListener("click", () => loadSkins(true));
      return;
    }
    const visible = visibleItems();
    state.chromaRenderedItems = state.view === "chromas" ? visible : [];
    const label = { owned: "已拥有", all: "全部皮肤", chromas: "全部炫彩" }[state.view];
    const heroCount = ["all", "chromas"].includes(state.view) ? new Set(visible.map((skin) => skin.championId || skin.championName)).size : 0;
    const acquisitionHint = state.acquisitionFallback ? " · 客户端未提供获取时间，已改按名称排列" : state.view === "all" && state.sort === "acquired" ? " · 英雄按最近获得的皮肤排列" : "";
    const staleHint = state.staleSnapshot ? ` · 历史快照${state.staleSnapshotAt ? `（${formatDateTime(state.staleSnapshotAt)}）` : ""}` : "";
    renderListMeta(label, " ", visible.length, " 款", heroCount ? [" · ", heroCount, " 位英雄"] : "", visible.length !== state.items.length ? [" · 共 ", state.items.length, " 款"] : "", acquisitionHint, staleHint);
    state.renderedSignature=collectionRenderSignature();
    const renderKey=[state.view,state.sort,state.descending,state.query,[...state.qualitySelections].join(','),state.status?.clientRegion,state.status?.serverId,state.status?.collectionAccount].join('|');
    if(visible.length && el.grid._collectionRenderKey===renderKey && el.grid.querySelector('[data-collection-id]')){
      if(state.view==='chromas'){reconcileChromaCatalog(visible,generation);applyChromaVisibility();return;}
      if(state.view==='all' || qualityGrouping)reconcileGroupedSkinCards(visible,generation,qualityGrouping);else reconcileCollectionCards(visible,generation);return;
    }
    cancelDeferredImages(el.grid);stopHoverVideo();
    el.grid._collectionRenderKey=renderKey;
    el.grid.replaceChildren();
    if (!visible.length) {
      if (!state.status?.connected) {
        el.listMeta.textContent = "";
        el.grid.innerHTML = '<div class="gameplay-empty"><span aria-hidden="true">◆</span><strong>等待英雄联盟客户端</strong><p>登录国服客户端并进入大厅后，这里会自动展示皮肤与炫彩收藏。</p></div>';
        return;
      }
      const message = state.view === "chromas" && !state.showUnownedChromas ? "当前没有已拥有的炫彩；可打开“显示未获取”查看完整目录。" : state.view === "chromas" && !state.showPrestigeChromas ? "当前没有符合条件的普通炫彩；可打开“显示臻彩”查看臻彩目录。" : "没有符合当前筛选条件的皮肤。";
      el.grid.innerHTML = `<div class="empty-state"><strong>暂时没有结果</strong><p>${escapeHTML(message)}</p></div>`;
      return;
    }
    if (state.view === "chromas") {
      renderChromaCatalog(visible, generation);
      applyChromaVisibility();
      return;
    }
    if (qualityGrouping) {
      renderRarityGroups(visible, generation);
      return;
    }
    if (state.view === "all") {
      renderChampionGroups(visible, generation);
      return;
    }
    configureSparseGrid(el.grid, visible.length);
    let index = 0;
    const appendChunk = () => {
      if (generation !== state.renderGeneration) return;
      const fragment = document.createDocumentFragment();
      const started=performance.now(),first=index===0;
      for (const end=Math.min(index+40,visible.length);index<end && (first || performance.now()-started<8);index++)fragment.append(makeSkinCard(visible[index],{detailItems:visible}));
      el.grid.append(fragment);
      if (index < visible.length) queueRenderFrame(appendChunk);
    };
    appendChunk();
  }

  function reconcileCollectionCards(visible,generation) {
    const mounted=new Map([...el.grid.querySelectorAll('[data-collection-id]')].map(card=>[card.dataset.collectionId,card]));
    const wanted=new Set(visible.map(skin=>String(skin.id)));
    for(const [id,card] of mounted)if(!wanted.has(id)){cancelDeferredImages(card);card.remove();}
    let index=0;
    const chunk=()=>{
      if(generation!==state.renderGeneration)return;
      const start=performance.now(),first=index===0;
      for(const end=Math.min(index+40,visible.length);index<end && (first || performance.now()-start<8);index++){
        const skin=visible[index],id=String(skin.id);let card=mounted.get(id);
        if(card){card._collectionSkin=skin;window.deepLegendsCollectionNewItems?.decorate(card,'skins',id);}
        else{card=makeSkinCard(skin,{detailItems:visible});mounted.set(id,card);}
        const old=el.grid.children[index];if(old!==card)el.grid.insertBefore(card,old || null);
      }
      if(index<visible.length)queueRenderFrame(chunk);
    };chunk();
  }

  function reconcileGroupedSkinCards(items,generation,rarity) {
    const groups=new Map(),mounted=new Map([...el.grid.querySelectorAll('[data-collection-id]')].map(n=>[n.dataset.collectionId,n]));
    const keyFor=skin=>rarity?`${readableRarity(skin)}/${skin.raritySubtier || ''}`:String(skin.championId || skin.championName || 'unknown');
    for(const skin of items){const key=keyFor(skin);if(!groups.has(key))groups.set(key,{key,skins:[]});groups.get(key).skins.push(skin);}
    const sections=new Map([...el.grid.children].map(section=>[section.dataset.collectionGroup || keyFor(section.querySelector('[data-collection-id]')?._collectionSkin || {}),section]));
    for(const [key,section] of sections)if(!groups.has(key)){cancelDeferredImages(section);section.remove();}
    const tasks=[];let position=0;
    for(const group of groups.values()) {
      const first=group.skins[0],name=rarity?(first.raritySubtier?`${readableRarity(first)} · ${first.raritySubtier}`:readableRarity(first)):(first.championName || `英雄 ID ${first.championId || '—'}`);
      let section=sections.get(group.key);
      if(!section){section=document.createElement('section');section.className='champion-group'+(rarity?' rarity-group':'');section.innerHTML='<header class="champion-heading"></header><div class="champion-skins"></div>';}
      section.dataset.collectionGroup=group.key;
      const heading=section.querySelector('.champion-heading'),owned=group.skins.filter(skin=>skin.owned).length;
      const html=`<div><h2>${escapeHTML(name)}</h2><span>${formatNumber(group.skins.length)} 款${rarity?'':` · 已拥有 ${formatNumber(owned)}`}</span></div>${rarity?'':`<span class="mastery-summary">${first.championMasteryPoints?`熟练度 ${formatNumber(first.championMasteryPoints)}${first.championMasteryLevel?` · 等级 ${formatNumber(first.championMasteryLevel)}`:''}`:'尚无熟练度记录'}</span>`}`;
      if(heading.innerHTML!==html)heading.innerHTML=html;
      const grid=section.querySelector('.champion-skins'),wanted=new Set(group.skins.map(skin=>String(skin.id)));
      for(const card of [...grid.children])if(!wanted.has(card.dataset.collectionId)){cancelDeferredImages(card);card.remove();}
      configureSparseGrid(grid,group.skins.length);
      if(el.grid.children[position]!==section)el.grid.insertBefore(section,el.grid.children[position] || null);position++;
      group.skins.forEach((skin,index)=>tasks.push(()=>{
        let card=mounted.get(String(skin.id));
        if(!card){card=makeSkinCard(skin,{detailItems:group.skins});mounted.set(String(skin.id),card);}
        else {card._collectionSkin=skin;card._collectionCandidates=group.skins;card.classList.toggle('is-locked',state.view==='all' && !skin.owned);window.deepLegendsCollectionNewItems?.decorate(card,'skins',skin.id);}
        if(grid.children[index]!==card)grid.insertBefore(card,grid.children[index] || null);
        return 1;
      }));
    }
    runRenderTasks(tasks,generation,'renderGeneration',40);
  }

  function renderRarityGroups(items, generation) {
    const groups = [];
    for (const skin of items) {
      const tier = readableRarity(skin);
      const subtier = skin.raritySubtier || "";
      const key = `${tier}/${subtier}`;
      let group = groups.find((item) => item.key === key);
      if (!group) {
        group = { key, name: subtier ? `${tier} · ${subtier}` : tier, hint: "", skins: [] };
        groups.push(group);
      }
      group.skins.push(skin);
    }
    const tasks = [];
    const displayOrder = groups.flatMap((group) => group.skins);
    for (const group of groups) {
      tasks.push(() => {
        const section = document.createElement("section");
        section.className = "champion-group rarity-group";
        section.innerHTML = `<header class="champion-heading"><div><h2>${escapeHTML(group.name)}</h2><span>${formatNumber(group.skins.length)} 款${group.hint ? ` · ${escapeHTML(group.hint)}` : ""}</span></div></header><div class="champion-skins"></div>`;
        group.grid = section.querySelector(".champion-skins");
        configureSparseGrid(group.grid, group.skins.length);
        el.grid.append(section);
        return 0;
      });
      for (const skin of group.skins) tasks.push(() => {group.grid?.append(makeSkinCard(skin, { detailItems: displayOrder }));return 1;});
    }
    runRenderTasks(tasks, generation, "renderGeneration",40);
  }

  function renderChampionGroups(items, generation) {
    const groups = [];
    for (const skin of items) {
      const previous = groups.at(-1);
      const key = String(skin.championId || skin.championName || "unknown");
      if (!previous || previous.key !== key) groups.push({ key, name: skin.championName || `英雄 ID ${skin.championId || "—"}`, points: Number(skin.championMasteryPoints || 0), level: Number(skin.championMasteryLevel || 0), skins: [] });
      groups.at(-1).skins.push(skin);
    }
    const tasks = [];
    for (const group of groups) {
      tasks.push(() => {
        const section = document.createElement("section");
        section.className = "champion-group";
        const ownedCount = group.skins.filter((skin) => skin.owned).length;
        section.innerHTML = `<header class="champion-heading"><div><h2>${escapeHTML(group.name)}</h2><span>${formatNumber(group.skins.length)} 款 · 已拥有 ${formatNumber(ownedCount)}</span></div><span class="mastery-summary">${group.points ? `熟练度 ${formatNumber(group.points)}${group.level ? ` · 等级 ${formatNumber(group.level)}` : ""}` : "尚无熟练度记录"}</span></header><div class="champion-skins"></div>`;
        group.grid = section.querySelector(".champion-skins");
        configureSparseGrid(group.grid, group.skins.length);
        el.grid.append(section);
        return 0;
      });
      for (const skin of group.skins) tasks.push(() => {group.grid?.append(makeSkinCard(skin, { detailItems: group.skins }));return 1;});
    }
    runRenderTasks(tasks, generation, "renderGeneration",40);
  }

  function renderChromaCatalog(items, generation) {
    const prestige = items.filter((item) => item.isPrestige);
    const fragment = document.createDocumentFragment();
    let prestigeGrid = null;
    if (prestige.length) {
      const section = document.createElement("section");
      section.className = "chroma-section prestige-section";
      section.dataset.collectionGroup="prestige";
      if (prestige.some((item) => item.owned)) section.classList.add("has-owned");
      section.innerHTML = `<header class="champion-heading"><div><h2>臻彩</h2><span>${formatNumber(prestige.length)} 款 · 独立原画</span></div></header><div class="chroma-prestige-grid"></div>`;
      prestigeGrid = section.querySelector(".chroma-prestige-grid");
      fragment.append(section);
    } else {
      const section = document.createElement("section");
      section.className = "chroma-prestige-status";
      section.innerHTML = `<strong>臻彩</strong><span>当前客户端没有返回同时具备炫彩关联与独立原画的可验证记录。</span>`;
      fragment.append(section);
    }
    const champions = new Map();
    for (const chroma of items) {
      const key = String(chroma.championId || chroma.championName || "unknown");
      if (!champions.has(key)) champions.set(key, { key, name: chroma.championName || `英雄 ID ${chroma.championId || "—"}`, points: Number(chroma.championMasteryPoints || 0), items: [], parents: new Map(), grid: null });
      const champion = champions.get(key);
      champion.items.push(chroma);
      const parentKey = String(chroma.parentSkinId || chroma.id);
      if (!champion.parents.has(parentKey)) champion.parents.set(parentKey, { name: chroma.parentSkinName || chroma.name, items: [] });
      champion.parents.get(parentKey).items.push(chroma);
    }
    el.grid.append(fragment);
    const championList = [...champions.values()];
    const prestigeTasks = [];
    if (prestigeGrid) {
      for (const item of prestige) prestigeTasks.push(() => {
        prestigeGrid.append(makeChromaCard(item, prestige));
        return 1;
      });
    }
    const tasks = [];
    for (let championIndex = 0; championIndex < championList.length; championIndex += 1) {
      const champion = championList[championIndex];
      tasks.push(() => {
        const section = document.createElement("section");
        section.className = "chroma-section champion-group";
        section.dataset.collectionGroup=champion.key;
        applyChromaGroupClasses(section, champion.items);
        section.innerHTML = `<header class="champion-heading"><div><h2>${escapeHTML(champion.name)}</h2><span class="chroma-section-summary" ${chromaSummaryAttributes(champion.items, "款炫彩")}></span></div><span class="mastery-summary">${champion.points ? `熟练度 ${formatNumber(champion.points)}` : "尚无熟练度记录"}</span></header><div class="chroma-stack-grid"></div>`;
        champion.grid = section.querySelector(".chroma-stack-grid");
        el.grid.append(section);
        return 0;
      });
      for (const [key,parent] of champion.parents) {
        let stack;
        tasks.push(() => {stack=makeChromaStack(parent,true);stack.dataset.collectionParent=key;champion.grid?.append(stack);return 0;});
        for (const item of parent.items) tasks.push(() => {stack.querySelector('.chroma-stack-cards').append(makeChromaMiniCard(item,parent.items));return 1;});
      }
    }
    if(prestigeTasks.length)runPrestigeTasks(prestigeTasks,generation,()=>queueRenderFrame(()=>runRenderTasks(tasks,generation,"renderGeneration",24)));
    else runRenderTasks(tasks,generation,"renderGeneration",40);
  }

  function runPrestigeTasks(tasks, generation, complete) {
    let index=0;
    const run=()=>{
      if(generation!==state.renderGeneration)return;
      const limit=index===0 && tasks.length<=48?48:24;
      for(let count=0;index<tasks.length && count<limit;count++)tasks[index++]();
      if(index<tasks.length){const frame=requestAnimationFrame(()=>{state.renderFrames.delete(frame);run();});state.renderFrames.add(frame);}
      else complete();
    };
    run();
  }

  function cancelRenderFrames() {
    for (const frame of state.renderFrames) cancelAnimationFrame(frame);
    for (const idle of state.renderIdleTasks || [])window.cancelIdleCallback?.(idle);state.renderIdleTasks?.clear();
    state.renderFrames.clear();
  }

  function queueRenderFrame(callback) {
    const frame = requestAnimationFrame(() => {
      state.renderFrames.delete(frame);
      if(window.requestIdleCallback){const tasks=state.renderIdleTasks ||= new Set();const idle=window.requestIdleCallback(()=>{tasks.delete(idle);callback();},{timeout:200});tasks.add(idle);}
      else callback();
    });
    state.renderFrames.add(frame);
  }

  function cancelPoolRenderFrames() {
    for (const frame of state.poolRenderFrames) cancelAnimationFrame(frame);
    state.poolRenderFrames.clear();
  }

  function queuePoolRenderFrame(callback) {
    const frame = requestAnimationFrame(() => {
      state.poolRenderFrames.delete(frame);
      callback();
    });
    state.poolRenderFrames.add(frame);
  }

  function runRenderTasks(tasks, generation, generationKey, firstCards = 0) {
    let index = 0;
    const run = () => {
      if (generation !== state[generationKey]) return;
      const started = performance.now();
      let completed = 0, cards = 0;
      const first = index === 0 && firstCards > 0;
      // Count cards, not group headings or empty stack containers.
      while (index < tasks.length && (first ? cards < firstCards : completed < 1 || performance.now() - started < 7)) {
        cards += Number(tasks[index++]()) || 0;
        completed += 1;
      }
      if (index < tasks.length) (generationKey === "poolRenderGeneration" ? queuePoolRenderFrame : queueRenderFrame)(run);
    };
    run();
  }

  function chromaVisibilityCounts(items) {
    let owned = 0;
    let ordinary = 0;
    let ownedOrdinary = 0;
    for (const item of items) {
      if (item.owned) owned += 1;
      if (!item.isPrestige) {
        ordinary += 1;
        if (item.owned) ownedOrdinary += 1;
      }
    }
    return { all: items.length, owned, ordinary, ownedOrdinary };
  }

  function applyChromaGroupClasses(node, items) {
    const counts = chromaVisibilityCounts(items);
    node.classList.toggle("has-owned", counts.owned > 0);
    node.classList.toggle("has-ordinary", counts.ordinary > 0);
    node.classList.toggle("has-owned-ordinary", counts.ownedOrdinary > 0);
    return counts;
  }

  function chromaSummaryAttributes(items, noun = "款") {
    const counts = chromaVisibilityCounts(items);
    const label = (count, owned) => `${formatNumber(count)} ${noun} · 已拥有 ${formatNumber(owned)}`;
    return `data-all="${label(counts.all, counts.owned)}" data-owned="${label(counts.owned, counts.owned)}" data-ordinary="${label(counts.ordinary, counts.ownedOrdinary)}" data-owned-ordinary="${label(counts.ownedOrdinary, counts.ownedOrdinary)}"`;
  }

  function makeChromaCard(chroma, candidates) {
    const card = el.template.content.firstElementChild.cloneNode(true);
    const image = card.querySelector("img");
    card.dataset.collectionId=String(chroma.id);card._collectionSkin=chroma;
    window.deepLegendsCollectionNewItems?.decorate(card,'chromas',chroma.id);
    const video = card.querySelector("video");
    const fallback = card.querySelector(".image-fallback");
    video.remove();
    image.alt = `${chroma.name}臻彩原画`;
    image.loading = "lazy";
    deferCardImageSources(image, fallback, chromaImageSources(chroma, "prestige"), true);
    const locked = !chroma.owned;
    card.classList.toggle("is-locked", locked);
    const status = card.querySelector(".skin-state");
    status.textContent = "";
    status.hidden = true;
    card.querySelector("strong").textContent = chroma.name;
    card.querySelector(".skin-hero").textContent = chroma.championName || `英雄 ID ${chroma.championId || "—"}`;
    card.querySelector(".skin-meta").textContent = `臻彩 · ID ${chroma.id}`;
    card.setAttribute("aria-label", `${locked ? "未获取，" : ""}查看 ${chroma.name} 炫彩详情`);
    card.addEventListener("click", () => openChromaDetails(chroma, candidates, { artworkMode: "prestige" }));
    return card;
  }

  function makeChromaStack(parent, deferCards = false) {
    const section = document.createElement("section");
    section.className = "chroma-stack";
    applyChromaGroupClasses(section, parent.items);
    section.innerHTML = `<header><div><strong>${escapeHTML(parent.name)}</strong><span class="chroma-stack-summary" ${chromaSummaryAttributes(parent.items)}></span></div><div class="chroma-row-controls" aria-label="横向浏览${escapeHTML(parent.name)}炫彩"><button class="control-icon-button" type="button" data-direction="previous" aria-label="向左查看更多炫彩">${navigationIcon("previous")}</button><button class="control-icon-button" type="button" data-direction="next" aria-label="向右查看更多炫彩">${navigationIcon("next")}</button></div></header><div class="chroma-stack-cards" role="group" aria-label="${escapeHTML(parent.name)}的炫彩列表"></div>`;
    const cards = section.querySelector(".chroma-stack-cards");
    for (const chroma of deferCards ? [] : parent.items) {
      const button=makeChromaMiniCard(chroma,parent.items);
      cards.append(button);
    }
    enableHorizontalNavigation(cards, section.querySelector('[data-direction="previous"]'), section.querySelector('[data-direction="next"]'), parent.items.length);
    return section;
  }

  function makeChromaMiniCard(chroma,candidates) {
    const button = document.createElement("button");
    button.dataset.collectionId=String(chroma.id);
    button._collectionSkin=chroma;
    button.className = `chroma-mini-card${chroma.owned ? " is-owned" : " is-locked"}${chroma.isPrestige ? " is-prestige-chroma" : ""}`;
    button.type = "button";
    window.deepLegendsCollectionNewItems?.decorate(button,'chromas',chroma.id);
    button.setAttribute("aria-label", `${chroma.owned ? "已拥有" : "未获取"}，查看 ${chroma.name}`);
    button.innerHTML = `<span class="chroma-mini-art"><img alt="" loading="lazy" decoding="async">${chroma.isPrestige ? '<span class="chroma-prestige-badge">臻彩</span>' : ""}${chroma.owned ? "" : '<span class="chroma-mini-lock" aria-hidden="true">🔒</span>'}</span><span class="chroma-mini-name">${escapeHTML(chromaDisplayName(chroma))}</span>`;
    const image = button.querySelector("img");
    const fallback = document.createElement("span");
    fallback.className = "image-fallback";
    fallback.textContent = "加载中";
    fallback.hidden = true;
    button.querySelector(".chroma-mini-art").append(fallback);
    deferCardImageSources(image, fallback, chromaImageSources(chroma, "ordinary"));
    button._collectionCandidates=candidates;
    button.addEventListener("click", () => openChromaDetails(button._collectionSkin, button._collectionCandidates, { artworkMode: "ordinary" }));
    return button;
  }

  function chromaDisplayName(chroma) {
    const name = String(chroma?.name || "").trim();
    const parent = String(chroma?.parentSkinName || "").trim();
    if (!name) return `炫彩 ${chroma?.id || "—"}`;
    if (!parent) return name;
    const compactName = name.replace(/\s+/g, " ");
    const compactParent = parent.replace(/\s+/g, " ");
    if (!compactName.startsWith(compactParent)) return name;
    const remainder = compactName.slice(compactParent.length);
    if (remainder && !/^[\s·:：\-—–_/（(【\[]/u.test(remainder)) return name;
    const suffix = remainder
      .replace(/^[\s·:：\-—–_/（(【\[]+/u, "")
      .replace(/[）)】\]]+$/u, "")
      .trim();
    return suffix || name;
  }

  function enableHorizontalNavigation(scroller, previousButton, nextButton, itemCount = 2) {
    const reducedMotion = window.matchMedia("(prefers-reduced-motion: reduce)").matches;
    const controls = previousButton.parentElement;
    let updateFrame = 0;
    const updateControls = () => {
      updateFrame = 0;
      const maximum = Math.max(0, scroller.scrollWidth - scroller.clientWidth);
      controls.hidden = maximum <= 1;
      previousButton.disabled = scroller.scrollLeft <= 1;
      nextButton.disabled = scroller.scrollLeft >= maximum - 1;
    };
    const scheduleUpdate = () => {
      if (!updateFrame) updateFrame = requestAnimationFrame(updateControls);
    };
    const move = (direction) => {
      scroller.scrollBy({ left: direction * Math.max(320, scroller.clientWidth * 0.72), behavior: reducedMotion ? "auto" : "smooth" });
    };
    previousButton.addEventListener("click", () => move(-1));
    nextButton.addEventListener("click", () => move(1));
    scroller.addEventListener("scroll", scheduleUpdate, { passive: true });
    scroller.addEventListener("pointerenter", scheduleUpdate, { once: true, passive: true });
    scroller.addEventListener("focusin", scheduleUpdate, { once: true, passive: true });
    scroller.addEventListener("wheel", (event) => {
      if (!event.shiftKey || scroller.scrollWidth <= scroller.clientWidth) return;
      event.preventDefault();
      scroller.scrollLeft += Math.abs(event.deltaY) >= Math.abs(event.deltaX) ? event.deltaY : event.deltaX;
    }, { passive: false });
    controls.hidden = itemCount < 2;
    previousButton.disabled = true;
    nextButton.disabled = itemCount < 2;
  }

  function localImageSources(paths) { return paths.map((path) => `/api/image?path=${encodeURIComponent(path)}`); }
  function navigationIcon(direction) {
    const path = direction === "previous" ? "m15 5-7 7 7 7" : "m9 5 7 7-7 7";
    return `<svg class="control-icon" viewBox="0 0 24 24" aria-hidden="true"><path d="${path}"/></svg>`;
  }
  function ordinaryChromaImageSources(chroma) {
    return [...new Set(localImageSources([chroma.tilePath, chroma.chromaPath, chroma.splashPath].filter(Boolean)))];
  }

  function chromaImageSources(chroma, mode = "ordinary") {
    if (mode === "prestige" && chroma.prestigeImageId) return [`/api/prestige-image?id=${encodeURIComponent(chroma.id)}`];
    return ordinaryChromaImageSources(chroma);
  }

  function updateChromaArtworkControl(chroma) {
    const canToggle = Boolean(chroma?.isPrestige && chroma?.prestigeImageId && ordinaryChromaImageSources(chroma).length);
    el.skinDialogArtwork.hidden = !canToggle;
    const showingPrestige = canToggle && state.detailArtworkMode === "prestige";
    const label = showingPrestige ? "切换到普通炫彩图" : "切换到臻彩原画";
    el.skinDialogArtwork.setAttribute("aria-label", label);
    el.skinDialogArtwork.dataset.tooltip = label;
    el.skinDialogArtwork.classList.toggle("is-active", showingPrestige);
    el.skinDialog.classList.toggle("is-prestige-dialog", showingPrestige);
  }

  function loadSelectedChromaArtwork(chroma, generation) {
    requestAnimationFrame(() => {
      if (generation !== state.detailGeneration || !el.skinDialog.open) return;
      el.skinDialogImage.fetchPriority = "high";
      loadImageSources(el.skinDialogImage, el.skinDialogFallback, chromaImageSources(chroma, state.detailArtworkMode), () => {
        if (generation !== state.detailGeneration || !el.skinDialog.open) return;
        state.detailMediaTimer = setTimeout(() => {
          if (generation === state.detailGeneration && el.skinDialog.open) loadDialogBackdrop(state.detailArtworkMode === "prestige" ? "" : chroma.parentSplashPath);
        }, 180);
        prefetchAdjacentChromaArtwork(generation);
      });
    });
  }

  function openChromaDetails(chroma, candidates = null, options = {}) {
    const generation = ++state.detailGeneration;
    clearTimeout(state.detailMediaTimer);
    // Opening the dialog must release all card hover-video connections.
    stopHoverVideo();
    state.selectedSkin = chroma;
    state.detailKind = "chroma";
    state.detailArtworkMode = chroma.isPrestige && options.artworkMode === "prestige" ? "prestige" : "ordinary";
    state.detailItems = candidates || state.items.filter((item) => Number(item.parentSkinId) === Number(chroma.parentSkinId));
    el.skinDialog.classList.add("is-chroma-dialog");
    updateChromaArtworkControl(chroma);
    el.skinDialogTitle.textContent = chroma.name;
    el.skinDialogHero.textContent = `${chroma.championName || `英雄 ID ${chroma.championId || "—"}`} · ${chroma.parentSkinName || "独立臻彩"}`;
    el.skinDialogStatus.textContent = chroma.owned ? "当前账号已拥有" : "当前账号未获取";
    const rows = [
      ["炫彩 ID", chroma.id],
      ["所属皮肤", chroma.parentSkinName || "独立臻彩"],
      ["分类", chroma.isPrestige ? "臻彩" : "普通炫彩"],
      ["品质", chroma.isPrestige ? "臻彩" : `${readableRarity(chroma)}${chroma.raritySubtier ? ` · ${chroma.raritySubtier}` : ""}`],
    ];
    if (chroma.owned) rows.push(["获取时间", chroma.acquiredAt ? formatDateTime(chroma.acquiredAt) : "客户端未提供"]);
    el.skinDialogData.innerHTML = rows.map(([label, value]) => `<dt>${escapeHTML(label)}</dt><dd>${escapeHTML(value)}</dd>`).join("");
    el.skinDialogImage.alt = `${chroma.name}炫彩预览`;
    resetDialogImage("正在读取预览…");
    resetVideo(el.skinDialogVideo);
    el.copySkinId.textContent = "复制炫彩 ID";
    updateDetailNavigation();
    if (!el.skinDialog.open) {
      el.skinDialog.showModal();
      window.desktopTheme?.setModalOpen?.(true);
    }
    loadSelectedChromaArtwork(chroma, generation);
  }

  function loadDialogBackdrop(path) {
    const image = el.skinDialogBackdrop;
    image.onload = null;
    image.onerror = null;
    image.hidden = true;
    image.removeAttribute("src");
    if (!path) return;
    image.onload = () => { image.hidden = false; };
    image.onerror = () => { image.hidden = true; image.removeAttribute("src"); };
    image.setAttribute("data-queued-src", `/api/image?path=${encodeURIComponent(path)}`);
  }

  function prefetchAdjacentChromaArtwork(generation) {
    if (state.detailKind !== "chroma" || state.detailItems.length < 2) return;
    const index = state.detailItems.findIndex((item) => Number(item.id) === Number(state.selectedSkin?.id));
    const chroma = state.detailItems[(index + 1) % state.detailItems.length];
    const source = chromaImageSources(chroma, state.detailArtworkMode)[0];
    if (!source || state.artworkPrefetchCache.has(source)) return;
    scheduleIdleTask(() => {
      if (generation !== state.detailGeneration || state.artworkPrefetchCache.has(source)) return;
      const image = new Image();
      state.artworkPrefetchCache.set(source, image);
      image.decoding = "async";
      image.onload = image.onerror = () => trimArtworkPrefetchCache();
      window.deepLegendsQueueImage?.(image, source);
    }, 1200);
  }

  function trimArtworkPrefetchCache() {
    while (state.artworkPrefetchCache.size > 36) state.artworkPrefetchCache.delete(state.artworkPrefetchCache.keys().next().value);
  }

  function scheduleIdleTask(callback, timeout = 900) {
    if ("requestIdleCallback" in window) return window.requestIdleCallback(callback, { timeout });
    return setTimeout(callback, Math.min(timeout, 300));
  }

  function configureSparseGrid(grid, count) {
    grid.classList.remove("is-sparse");
    grid.style.removeProperty("--sparse-columns");
    grid.style.removeProperty("--sparse-max-width");
  }

  function renderCollectionSkeleton(view = state.view) {
    const cards='<div class="skin-card" aria-hidden="true"><div class="skin-art skeleton"></div></div>'.repeat(8);
    const heading='<header class="champion-heading" aria-hidden="true"><div><h2><span class="skeleton-line"></span></h2><span>&nbsp;</span></div></header>';
    if(view==='chromas')return `<section class="chroma-section prestige-section has-owned collection-skeleton">${heading}<div class="chroma-prestige-grid">${cards}</div></section><section class="chroma-section champion-group has-owned has-ordinary has-owned-ordinary collection-skeleton">${heading}<div class="chroma-stack-grid"><div class="chroma-stack"><header><strong class="skeleton-line">&nbsp;</strong></header><div class="chroma-stack-cards">${'<div class="chroma-mini-card skeleton" aria-hidden="true"></div>'.repeat(4)}</div></div></div></section>`;
    return view==='all'||state.qualitySelections.size||state.sort==='rarity'?`<section class="champion-group collection-skeleton">${heading}<div class="champion-skins">${cards}</div></section>`:cards;
  }

  function makeSkinCard(skin, options = {}) {
    const card = el.template.content.firstElementChild.cloneNode(true);
    card.dataset.collectionId=String(skin.id);card._collectionSkin=skin;
    window.deepLegendsCollectionNewItems?.decorate(card,'skins',skin.id);
    const video = card.querySelector("video");
    const image = card.querySelector("img");
    const fallback = card.querySelector(".image-fallback");
    image.alt = `${skin.championName ? `${skin.championName}的` : ""}${skin.name}皮肤原画`;
    fallback.setAttribute("aria-label", `${skin.name}没有可用预览`);
    deferCardImageSources(image, fallback, skinImageSources(skin));
    prepareSkinVideo(video, image, fallback, skinVideoPath(skin), card);
    const locked = options.locked ?? (state.view === "all" && !skin.owned);
    card.classList.toggle("is-locked", locked);
    const status = card.querySelector(".skin-state");
    const showPoolState = options.poolState || (state.view === "all" && !skin.owned && Boolean(skin.poolName));
    status.textContent = showPoolState ? "三合一剩余" : "";
    status.hidden = !showPoolState;
    card.querySelector("strong").textContent = skin.name;
    card.querySelector(".skin-hero").textContent = skin.championName || `英雄 ID ${skin.championId || "—"}`;
    card.querySelector(".skin-meta").textContent = `${readableRarity(skin)}${skin.raritySubtier ? ` · ${skin.raritySubtier}` : ""} · ID ${skin.id}`;
    card.setAttribute("aria-label", `${locked ? "未拥有，" : ""}查看 ${skin.name} 详情`);
    card.addEventListener("click", () => openSkinDetails(card._collectionSkin, card._collectionCandidates || options.detailItems || state.items));
    return card;
  }

  function imagePaths(skin) { return [...new Set([skin.splashPath, skin.tilePath, skin.loadScreenPath].filter(Boolean))]; }
  function skinImageSources(skin) {
    const sources = localImageSources(imagePaths(skin));
    const skinId = Number(skin?.id);
    if (Number.isInteger(skinId) && skinId >= 1000) sources.push(`/api/skin-art?id=${skinId}`);
    return sources;
  }
  function skinVideoPath(skin) { return skin.collectionVideoPath || skin.splashVideoPath || skin.cardHoverVideoPath; }
  // Hover video is independent from the image queue and must stop on navigation or hidden state.
  function stopHoverVideo() {
    const current = state.hoverVideo;
    if (!current) return;
    state.hoverVideo = null;
    // Remove src and load to release the connection; pause alone retains it.
    resetVideo(current.video);
    // Restore the current image state, never the snapshot from before video playback.
    const loaded = current.image.classList.contains("is-loaded");
    current.image.hidden = false;
    current.fallback.hidden = loaded;
  }
  function prepareSkinVideo(video, image, fallback, path, card) {
    video.hidden = true;
    video.removeAttribute("src");
    if (!path) return;
    const start = () => {
      if (state.hoverVideo?.video === video) return;
      stopHoverVideo();
      state.hoverVideo = { video, image, fallback };
      loadSkinVideo(video, image, fallback, path);
    };
    const stop = () => { if (state.hoverVideo?.video === video) stopHoverVideo(); };
    card.addEventListener("pointerenter", start, { passive: true });
    card.addEventListener("focus", start, { passive: true });
    card.addEventListener("pointerleave", stop, { passive: true });
    card.addEventListener("blur", stop, { passive: true });
  }
  function loadSkinVideo(video, image, fallback, path) {
    resetVideo(video);
    if (!path) return;
    video.src = `/api/media?path=${encodeURIComponent(path)}`;
    video.oncanplay = () => {
      video.hidden = false;
      image.hidden = true;
      fallback.hidden = true;
      video.play().catch(() => {});
    };
    video.onerror = () => resetVideo(video);
  }
  function resetVideo(video) {
    try { video.pause(); } catch (_) {}
    video.oncanplay = null;
    video.onerror = null;
    video.hidden = true;
    video.removeAttribute("src");
    try { video.load(); } catch (_) {}
  }
  function clearCardImageWatchdog(image) {
    const timer = state.cardImageWatchdogs.get(image);
    if (timer === undefined) return;
    clearTimeout(timer);
    state.cardImageWatchdogs.delete(image);
  }
  // Bound watchdog diagnostics to one sample per ten seconds; never include item identity.
  function reportCardImageStall(sourceIndex, url) {
    const now = Date.now();
    if (now - state.lastCardImageStallReportAt < CARD_IMAGE_STALL_REPORT_INTERVAL_MS) return;
    state.lastCardImageStallReportAt = now;
    window.reportFlowDiagnostic?.("card_image_stalled", "watchdog", {
      activeCardImages: state.activeCardImages,
      queued: state.cardImageQueue.length,
      sourceIndex,
      // Unknown sources remain absent instead of guessing LCU.
      imageSource: window.deepLegendsImageSourceLabel?.(url),
    });
  }
  function loadImageSources(image, fallback, sources, onComplete = null) {
    let index = 0;
    let completed = false;
    const complete = () => {
      if (completed) return;
      completed = true;
      clearCardImageWatchdog(image);
      onComplete?.();
    };
    image.onload = null;
    image.onerror = null;
    image.removeAttribute("src");
    image.classList.remove("is-loaded");
    image.hidden = false;
    fallback.hidden = false;
    const next = () => {
      clearCardImageWatchdog(image);
      if (index >= sources.length) { image.hidden = true; fallback.textContent = fallback.dataset.emptyText || "暂无预览"; fallback.hidden = false; complete(); return; }
      const sourceIndex = index;
      const source = sources[index++];
      image.setAttribute("data-queued-src", source);
      // Once every queue candidate is exhausted, remove src and release its observer slot.
      if (typeof setTimeout !== "function") return;
      const timer = setTimeout(() => {
        state.cardImageWatchdogs.delete(image);
        // 只有卡片任务才上报：loadImageSources 也被皮肤/炫彩详情弹窗复用，弹窗图
        // 不占第一层名额，把它报成 card_image_stalled 会污染「名额是否泄漏」这个判据。
        if (state.cardImageJobs.has(image)) reportCardImageStall(sourceIndex, source);
        next();
      }, CARD_IMAGE_STALL_MS);
      timer?.unref?.();
      state.cardImageWatchdogs.set(image, timer);
    };
    image.onload = () => {
      if (completed) return;
      clearCardImageWatchdog(image);
      image.classList.add("is-loaded"); fallback.hidden = true; complete();
    };
    // Late errors cannot advance a source already advanced by the watchdog.
    image.onerror = () => {
      if (completed) return;
      if (index > 0 && sources[index - 1] !== image.getAttribute("data-queued-src")) return;
      next();
    };
    next();
  }

  function cardImageObserverRoot(image) {
    if (!image?.isConnected || el.appScroll?.contains(image)) return el.appScroll;
    for (let node = image.parentElement; node && node !== document.body; node = node.parentElement) {
      const style = window.getComputedStyle(node);
      if (/(auto|scroll)/.test(`${style.overflow} ${style.overflowY} ${style.overflowX}`)) return node;
    }
    return null;
  }

  function ensureCardImageObserver(image = null) {
    if (!("IntersectionObserver" in window)) return null;
    const root = cardImageObserverRoot(image);
    const observers = state.cardImageObservers ||= new Map();
    if (observers.has(root)) return observers.get(root);
    const observer = new IntersectionObserver((entries) => {
      for (const entry of entries) {
        const job = state.cardImageJobs.get(entry.target);
        if (job?.observer && job.observer !== observer) continue;
        if (entry.isIntersecting) {
          if (job && !job.cancelled) enqueueCardImageJob(job);
          // Observe queued images until admission.
          const current = state.cardImageJobs.get(entry.target);
          if (!current || current.active || current.done || current.cancelled) observer.unobserve(entry.target);
          continue;
        }
        // 已排队但未拿到名额的卡片离开预取范围时撤回，避免挤占当前屏幕的队列。
        if (!job || job.cancelled || job.done || job.active) continue;
        if (!withdrawCardImageJob(job)) continue;
        observer.observe(entry.target);
      }
    }, { root, rootMargin: "620px 0px" });
    observers.set(root, observer);
    if (root === el.appScroll) state.cardImageObserver = observer;
    return observer;
  }

  function cardImageVisible(job) {
    const image = job.image;
    if (!image.isConnected || image.closest("[hidden]") || !image.getClientRects().length) return false;
    const rect = image.getBoundingClientRect();
    const root = cardImageObserverRoot(image);
    const viewport = root ? root.getBoundingClientRect() : { top: 0, left: 0, bottom: window.innerHeight, right: window.innerWidth };
    let top = Math.max(0, viewport.top), left = Math.max(0, viewport.left);
    let bottom = Math.min(window.innerHeight, viewport.bottom), right = Math.min(window.innerWidth, viewport.right);
    const horizontal = image.closest(".chroma-stack-cards");
    if (horizontal) {
      const clip = horizontal.getBoundingClientRect();
      top = Math.max(top, clip.top); left = Math.max(left, clip.left);
      bottom = Math.min(bottom, clip.bottom); right = Math.min(right, clip.right);
    }
    return rect.bottom > top && rect.top < bottom && rect.right > left && rect.left < right;
  }

  function scheduleCardImageHealthCheck() {
    if (state.destroyed || state.cardImageHealthTimer || !state.cardImageJobRegistry?.size) return;
    state.cardImageHealthTimer = setTimeout(() => {
      state.cardImageHealthTimer = 0;
      if (state.destroyed) return;
      checkCardImageHealth();
      scheduleCardImageHealthCheck();
    }, 2000);
    state.cardImageHealthTimer?.unref?.();
  }

  function checkCardImageHealth() {
    pumpCardImageQueue();
    if (document.hidden || state.section && state.section !== "favorites") return;
    const now = Date.now();
    for (const job of state.cardImageJobRegistry || []) {
      if (!job.image.isConnected && now - job.createdAt >= 2000) {
        job.cancelled = true;
        clearCardImageWatchdog(job.image);
        finishCardImageJob(job, false);
      }
    }
    let fallbackCount = 0;
    const jobs = [...(state.cardImageJobRegistry || [])].filter(job => !job.done && !job.cancelled && job.image.isConnected);
    for (const job of jobs) {
      if (job.active) continue;
      const observer = ensureCardImageObserver(job.image);
      if (observer !== job.observer) {
        job.observer?.unobserve(job.image);
        job.observer = observer;
        observer?.observe(job.image);
      }
      if (job.image.dataset.cardImage === "pending" && now - job.createdAt >= 2000 && cardImageVisible(job)) {
        enqueueCardImageJob(job);
        fallbackCount += 1;
      }
    }
    if (fallbackCount) window.reportFlowDiagnostic?.("card_image_observer_fallback", "visible-pending", { count: fallbackCount });
    const waiting = jobs.filter(job => !job.active && !job.done && !job.cancelled);
    if (!waiting.some(job => now - job.createdAt > 5000)) return;
    if (state.lastCardImageStateReportAt != null && now - state.lastCardImageStateReportAt < 30000) return;
    state.lastCardImageStateReportAt = now;
    const active = jobs.filter(job => job.active && !job.done);
    const pending = waiting.filter(job => job.image.dataset.cardImage === "pending");
    window.reportFlowDiagnostic?.("collection_card_image_state", "waiting", {
      activeCount: state.activeCardImages, activeJobs: active.length,
      queued: waiting.filter(job => job.queued).length, pendingObserved: pending.filter(job => job.observer).length,
      visiblePending: pending.filter(cardImageVisible).length,
      observerRootOk: jobs.every(job => el.appScroll?.contains(job.image)),
      oldestActiveAgeMs: active.reduce((oldest, job) => Math.max(oldest, now - job.startedAt), 0),
    });
  }

  function reconcileCardImageSlots() {
    const beforeCount = state.activeCardImages;
    const beforeRemoteCount = state.activePrestigeCardImages;
    let active = 0, remote = 0;
    for (const job of state.cardImageJobRegistry || []) {
      if (job.active && !job.image.isConnected) {
        job.cancelled = true;
        clearCardImageWatchdog(job.image);
        job.image.onload = null;
        job.image.onerror = null;
        job.image.removeAttribute("src");
        job.image.removeAttribute("data-queued-src");
        finishCardImageJob(job, false);
        continue;
      }
      if (!job.active || job.done || !job.image.isConnected) continue;
      active += 1;
      if (job.remote) remote += 1;
    }
    state.activeCardImages = active;
    state.activePrestigeCardImages = remote;
    if (beforeCount !== active || beforeRemoteCount !== remote) {
      window.reportFlowDiagnostic?.("card_image_slot_reconciled", "reconciled", {
        beforeCount, afterCount: active, beforeRemoteCount, afterRemoteCount: remote,
      });
    }
  }

  function withdrawCardImageJob(job) {
    const index = state.cardImageQueue.indexOf(job);
    if (index < 0) return false;
    state.cardImageQueue.splice(index, 1);
    job.queued = false;
    job.image.dataset.cardImage = "pending";
    return true;
  }

  function deferCardImageSources(image, fallback, sources, remote = false) {
    clearCardImageWatchdog(image);
    image.onload = null;
    image.onerror = null;
    image.removeAttribute("src");
    image.classList.remove("is-loaded");
    image.hidden = false;
    image.fetchPriority = remote ? "low" : "auto";
    fallback.textContent = "加载中";
    fallback.dataset.emptyText = "暂无预览";
    fallback.hidden = false;
    const previous = state.cardImageJobs.get(image);
    if (previous && !previous.done) {
      previous.cancelled = true;
      finishCardImageJob(previous, false);
    }
    const job = { image, fallback, sources, remote, active: false, queued: false, done: false, cancelled: false, createdAt: Date.now(), startedAt: 0, observer: null };
    (state.cardImageJobRegistry ||= new Set()).add(job);
    state.cardImageJobs.set(image, job);
    image.dataset.cardImage = "pending";
    const observer = ensureCardImageObserver(image);
    job.observer = observer;
    if (observer) observer.observe(image);
    else enqueueCardImageJob(job);
    scheduleCardImageHealthCheck();
  }

  function enqueueCardImageJob(job) {
    if (job.done || job.cancelled || job.active || job.queued) return;
    if (!job.image.isConnected) {
      requestAnimationFrame(() => {
        if (!job.done && !job.cancelled) enqueueCardImageJob(job);
      });
      return;
    }
    job.queued = true;
    job.image.dataset.cardImage = "queued";
    state.cardImageQueue.push(job);
    pumpCardImageQueue();
  }

  function pumpCardImageQueue() {
    if (state.destroyed) return;
    reconcileCardImageSlots();
    while (state.activeCardImages < 8) {
      let index = state.cardImageQueue.findIndex((job) => !job.cancelled && !job.done && !job.active && !job.remote);
      if (index < 0 && state.activePrestigeCardImages < 2) index = state.cardImageQueue.findIndex((job) => !job.cancelled && !job.done && !job.active);
      if (index < 0) return;
      const [job] = state.cardImageQueue.splice(index, 1);
      job.queued = false;
      if (job.cancelled || job.done || job.active) continue;
      if (!job.image.isConnected) { job.cancelled = true; finishCardImageJob(job, false); continue; }
      job.active = true;
      job.startedAt = Date.now();
      state.activeCardImages += 1;
      if (job.remote) state.activePrestigeCardImages += 1;
      job.image.dataset.cardImage = "loading";
      // Admitted images load eagerly.
      job.image.loading = "eager";
      loadImageSources(job.image, job.fallback, job.sources, () => finishCardImageJob(job));
    }
  }

  function finishCardImageJob(job, pump = true) {
    if (job.done) return;
    job.done = true;
    if (job.active) {
      state.activeCardImages = Math.max(0, state.activeCardImages - 1);
      if (job.remote) state.activePrestigeCardImages = Math.max(0, state.activePrestigeCardImages - 1);
    }
    job.active = false;
    job.queued = false;
    delete job.image.dataset.cardImage;
    job.observer?.unobserve(job.image);
    state.cardImageJobs.delete(job.image);
    state.cardImageJobRegistry?.delete(job);
    if (!state.cardImageJobRegistry?.size) { clearTimeout(state.cardImageHealthTimer); state.cardImageHealthTimer = 0; }
    if (pump) pumpCardImageQueue();
  }

  function cancelDeferredImages(container) {
    if (!container) return;
    for (const image of container.querySelectorAll("img[data-card-image]")) {
      const job = state.cardImageJobs.get(image);
      if (!job || job.done) continue;
      job.cancelled = true;
      job.observer?.unobserve(image);
      clearCardImageWatchdog(image);
      image.onload = null;
      image.onerror = null;
      image.removeAttribute("src");
      image.removeAttribute("data-queued-src");
      finishCardImageJob(job, false);
    }
    state.cardImageQueue = state.cardImageQueue.filter((job) => !job.cancelled && !job.done);
    pumpCardImageQueue();
  }

  function resetDialogImage(message) {
    loadDialogBackdrop("");
    // Cancel the previous artwork watchdog before rebuilding its image.
    clearCardImageWatchdog(el.skinDialogImage);
    el.skinDialogImage.onload = null;
    el.skinDialogImage.onerror = null;
    el.skinDialogImage.removeAttribute("src");
    el.skinDialogImage.classList.remove("is-loaded");
    el.skinDialogImage.hidden = true;
    el.skinDialogFallback.textContent = message;
    el.skinDialogFallback.dataset.emptyText = "暂无预览";
    el.skinDialogFallback.hidden = false;
  }

  async function openSkinDetails(skin, candidates = null) {
    const generation = ++state.detailGeneration;
    clearTimeout(state.detailMediaTimer);
    // Dialogs interrupt hover ownership.
    stopHoverVideo();
    state.selectedSkin = skin;
    state.detailKind = "skin";
    state.detailItems = candidates || state.items;
    el.skinDialog.classList.remove("is-chroma-dialog");
    el.skinDialog.classList.remove("is-prestige-dialog");
    el.skinDialogArtwork.hidden = true;
    el.copySkinId.textContent = "复制皮肤 ID";
    el.skinDialogTitle.textContent = skin.name;
    el.skinDialogHero.textContent = skin.championName || `英雄 ID ${skin.championId || "—"}`;
    el.skinDialogStatus.textContent = skin.owned ? "当前账号已拥有" : skin.poolName ? "当前三合一仍可获得" : "当前账号未拥有";
    updateDetailNavigation();
    renderSkinDetailData(skin, null);
    el.skinDialogImage.alt = `${skin.name}皮肤原画`;
    resetDialogImage("正在读取原画…");
    resetVideo(el.skinDialogVideo);
    if (!el.skinDialog.open) {
      el.skinDialog.showModal();
      window.desktopTheme?.setModalOpen?.(true);
    }
    requestAnimationFrame(() => {
      if (generation !== state.detailGeneration || !el.skinDialog.open) return;
      el.skinDialogImage.fetchPriority = "high";
      loadImageSources(el.skinDialogImage, el.skinDialogFallback, skinImageSources(skin), () => {
        if (generation !== state.detailGeneration || !el.skinDialog.open) return;
        state.detailMediaTimer = setTimeout(() => {
          if (generation === state.detailGeneration && el.skinDialog.open) loadSkinVideo(el.skinDialogVideo, el.skinDialogImage, el.skinDialogFallback, skinVideoPath(skin));
        }, 650);
      });
    });
    const cached = state.skinDetailCache.get(Number(skin.id));
    if (cached) {
      renderSkinDetailData(cached.skin || skin, cached.details || {});
      prefetchAdjacentSkinDetails();
      return;
    }
    try {
      const payload = await getSkinDetails(skin.id);
      if (generation !== state.detailGeneration || state.selectedSkin?.id !== skin.id) return;
      state.skinDetailCache.set(Number(skin.id), payload);
      renderSkinDetailData(payload.skin || skin, payload.details || {});
      prefetchAdjacentSkinDetails();
    } catch (error) {
      if (generation !== state.detailGeneration || error.name === "RequestCancelled") return;
      renderSkinDetailData(skin, {});
    }
  }

  function updateDetailNavigation() {
    const items = state.detailItems || [];
    const index = items.findIndex((item) => Number(item.id) === Number(state.selectedSkin?.id));
    const disabled = items.length < 2 || index < 0;
    el.skinDialogPrevious.disabled = disabled;
    el.skinDialogNext.disabled = disabled;
    el.skinDialogPrevious.hidden = disabled;
    el.skinDialogNext.hidden = disabled;
    if (!disabled) {
      el.skinDialogPrevious.setAttribute("aria-label", `查看上一款，共 ${items.length} 款`);
      el.skinDialogNext.setAttribute("aria-label", `查看下一款，共 ${items.length} 款`);
    }
  }

  function navigateDetail(direction) {
    const items = state.detailItems || [];
    if (items.length < 2) return;
    const current = items.findIndex((item) => Number(item.id) === Number(state.selectedSkin?.id));
    const next = items[(current + direction + items.length) % items.length];
    if (state.detailKind === "chroma") openChromaDetails(next, items, { artworkMode: state.detailArtworkMode });
    else openSkinDetails(next, items);
  }

  function prefetchAdjacentSkinDetails() {
    if (state.detailKind !== "skin" || state.detailItems.length < 2) return;
    const index = state.detailItems.findIndex((item) => Number(item.id) === Number(state.selectedSkin?.id));
    const skin = state.detailItems[(index + 1) % state.detailItems.length];
    if (!skin || state.skinDetailCache.has(Number(skin.id))) return;
    const generation = state.detailGeneration;
    scheduleIdleTask(() => {
      if (generation !== state.detailGeneration) return;
      getSkinDetails(skin.id).catch(() => {});
    }, 1000);
  }

  function getSkinDetails(id) {
    const key = Number(id);
    const cached = state.skinDetailCache.get(key);
    if (cached) return Promise.resolve(cached);
    const pending = state.skinDetailPromises.get(key);
    if (pending) return pending;
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), 12000);
    const request = fetch(`/api/skin-details?id=${encodeURIComponent(key)}`, { headers: { Accept: "application/json" }, signal: controller.signal })
      .then(async (response) => {
        if (!response.ok) throw new Error((await response.text()).trim() || `本地服务返回 HTTP ${response.status}`);
        return response.json();
      })
      .then((payload) => {
        state.skinDetailCache.set(key, payload);
        while (state.skinDetailCache.size > 320) state.skinDetailCache.delete(state.skinDetailCache.keys().next().value);
        return payload;
      })
      .finally(() => {
        clearTimeout(timer);
        state.skinDetailPromises.delete(key);
      });
    state.skinDetailPromises.set(key, request);
    return request;
  }

  function renderSkinDetailData(skin, details) {
    const rows = [
      ["皮肤 ID", skin.id],
      ["英雄 ID", skin.championId || "—"],
      ["品质", `${readableRarity(skin)}${skin.raritySubtier ? ` · ${skin.raritySubtier}` : ""}`],
      ["价格", skin.rarityTier === "圣堂" ? "圣堂花火 80 抽" : details === null ? "正在读取…" : details.priceKnown ? `${formatNumber(details.priceRp)} RP` : "客户端未提供 RP 价格"],
    ];
    if (skin.isVariant && skin.parentSkinId) rows.push(["形态", `包含于主皮肤（ID ${skin.parentSkinId}）`]);
    if (skin.owned) rows.push(["获取时间", skin.acquiredAt ? formatDateTime(skin.acquiredAt) : "客户端未提供"]);
    if (details?.hasBorder) rows.push(["加载界面边框", details.borderOwnershipKnown ? (details.ownsBorder ? "已拥有" : "未拥有") : "皮肤支持边框，但客户端未提供拥有状态"]);
    el.skinDialogData.innerHTML = rows.map(([label, value]) => `<dt>${escapeHTML(label)}</dt><dd>${escapeHTML(value)}</dd>`).join("");
  }

  async function loadAccount() {
    const collectionAccount=[state.status?.clientRegion,state.status?.serverId,state.status?.collectionAccount].join("|");
    const requestSeq = (state.accountRequestSeq || 0) + 1;
    state.accountRequestSeq = requestSeq;
    if (!state.status?.connected) {
      state.accountLoaded = false;
      state.account = null;
      delete el.accountContent._accountMarkup;
      if (el.accountLiveState) {
        el.accountLiveState.textContent = "等待客户端";
        el.accountLiveState.className = "state-chip";
      }
      el.accountContent.innerHTML = '<div class="gameplay-empty"><span aria-hidden="true">◉</span><strong>等待英雄联盟客户端</strong><p>登录国服客户端并进入大厅后，这里会按类别展示战利品、皮肤物品和待领取奖励。</p></div>';
      return;
    }
    if (!el.accountContent._accountMarkup) el.accountContent.innerHTML = '<div class="account-loading"><div class="skeleton-line"></div><div class="skeleton-line"></div><div class="skeleton-line"></div></div>';
    try {
      const payload = await api("/api/account", {}, "account", 15000);
      if (requestSeq !== state.accountRequestSeq || collectionAccount!==[state.status?.clientRegion,state.status?.serverId,state.status?.collectionAccount].join("|") || state.destroyed || !state.status?.connected) return;
      state.account = payload;
      state.accountLoaded = true;
      const summoner = payload.summoner || {};
      const account = payload.account || {};
      const loot = (Array.isArray(account.loot) ? account.loot : []).filter(item => !item?.blank);
      const displayLoot = [...loot];
      const groups = new Map(["材料", "宝箱", "英雄", "皮肤", "小小英雄", "永恒星碑", "表情", "守卫", "图标"].map(category => [category, new Map()]));
      for (const item of displayLoot) groups.get(item.category)?.set(String(item.lootId || ""), item);
      const accountPending = (account.capabilities || []).some(item => item.name === "player-loot" && item.state === "pending");
      for (const category of ["英雄", "皮肤", "表情", "守卫", "图标"]) {
        const items = [...groups.get(category).values()].filter(item => !item.dataPending);
        if (!items.length && accountPending) continue;
        window.deepLegendsCollectionNewItems?.update("loot-" + lootCategorySlug(category), items.map(item => ({
          id: item.lootId, owned: category === "皮肤" ? item.skinOwnedKnown && item.skinOwned : item.ownedKnown && item.owned,
        })));
      }
      const lootPending = loot.some(item => item.dataPending) || accountPending;
      if (account.sanctumSparksKnown) groups.get("材料").set("CURRENCY_ANCIENT_SPARK", {
        lootId: "CURRENCY_ANCIENT_SPARK",
        displayName: "圣堂花火",
        category: "材料",
        kind: "圣堂货币",
        count: Number(account.sanctumSparks || 0),
        asset: "/loot-icons/sanctum-spark.svg",
      });
      const rewards = Array.isArray(account.rewards) ? account.rewards : [];
      const capabilities = Array.isArray(account.capabilities) ? account.capabilities : [];
      const skinLoot = groups.get("皮肤");
      let skinLootQuantity = 0;
      for (const item of skinLoot.values()) skinLootQuantity += Number(item.count || 0);
      const rewardQuantity = rewards.reduce((total, grant) => total + (grant.items || []).reduce((subtotal, item) => subtotal + Number(item.quantity || 1), 0), 0);
      const capabilityRows = capabilities.map((item) => `<div class="capability-row"><div><strong>${escapeHTML(capabilityName(item.name))}</strong><small>${escapeHTML(item.detail || "本机客户端已返回数据")}</small></div><span class="state-chip ${escapeHTML(item.state)}">${escapeHTML(sourceStateLabel(item.state))}</span><b>${formatNumber(item.count)}</b></div>`).join("");
      const rewardCards = rewards.map((grant) => {
        const items = (grant.items || []).map((item) => `${escapeHTML(item.title || item.itemType || item.itemId || "奖励")} × ${formatNumber(item.quantity || 1)}`).join("、") || "客户端未提供明细";
        return `<article class="reward-card"><div><span class="state-chip">${escapeHTML(rewardStatusLabel(grant.status))}</span><strong>${escapeHTML(grant.title || "待领取奖励")}</strong></div><p>${items}</p>${grant.description ? `<small>${escapeHTML(grant.description)}</small>` : ""}<time>${grant.dateCreated ? escapeHTML(formatDateTime(grant.dateCreated)) : "创建时间未知"}</time></article>`;
      }).join("");
      el.accountLiveState.textContent = state.status?.eventStream ? "自动更新" : "已连接";
      el.accountLiveState.className = `state-chip ${state.status?.eventStream ? "success" : ""}`;
	  const profileName = playerName(summoner);
	  const profileIcon = window.deepLegendsGameIcons?.iconFigure?.("profile", summoner.profileIconId, profileName, "summoner-avatar", false)
		|| `<span class="game-icon is-summoner-avatar"><span aria-hidden="true">${escapeHTML(profileName.slice(0, 1) || "?")}</span></span>`;
	  const backgroundArt = window.deepLegendsOverviewArt?.render(summoner) || (summoner.backgroundSource && summoner.backgroundPath
		? `<img class="summoner-strip-art account-hero-art" data-queued-src="/api/champion-asset?source=${encodeURIComponent(summoner.backgroundSource)}&path=${encodeURIComponent(summoner.backgroundPath)}" alt="" aria-hidden="true" decoding="async" data-game-image>`
		: "");
      const content = el.accountContent;
      const markup = collectionAccount;
      const sectionHTML = (category, cards = "") => `<section class="account-section loot-section loot-category category-${lootCategorySlug(category)}"><div class="loot-category-heading"><span class="loot-category-icon" aria-hidden="true">${lootCategoryIcon(category)}</span><h3>${escapeHTML(category)}</h3></div><div class="loot-card-grid">${cards}</div></section>`;
      const regions = {
        backgroundArt, profileIcon, name: escapeHTML(profileName), level: `等级 ${formatNumber(summoner.summonerLevel)} · 本机只读连接`,
        skins: `${formatNumber(skinLoot.size)} 种 · ${formatNumber(skinLootQuantity)} 件`,
        rewards: `${formatNumber(rewards.length)} 组 · ${formatNumber(rewardQuantity)} 件`,
        rewardGroups: `${formatNumber(rewards.length)} 组`,
        rewardBody: rewardCards ? `<div class="reward-grid">${rewardCards}</div>` : '<div class="empty-state compact"><strong>没有待领取奖励</strong><p>工具会扫描奖励账本、任务与事件中心。</p></div>',
        sources: capabilityRows || '<p class="muted">尚无能力状态</p>',
        notice: lootPending ? '<div class="notice" data-account-pending role="status">客户端数据暂未同步，可稍后重试</div>' : "",
        empty: [...groups.values()].some(group => group.size) ? "" : '<div class="empty-state" data-account-empty><strong>仓库当前没有可展示物品</strong></div>',
      };
      if (markup !== el.accountContent._accountMarkup) {
        const cardMarkup = new Map();
        const sections = [];
        for (const [category, group] of groups) {
          if (!group.size) continue;
          const cards = [];
          for (const [id, item] of group) {
            const html = lootCard(item);
            cardMarkup.set(id, html);
            cards.push(html);
          }
          sections.push(sectionHTML(category, cards.join("")));
        }
        content.innerHTML = `<section class="account-hero">${regions.backgroundArt}${regions.profileIcon}<div class="account-identity"><p class="eyebrow">当前召唤师</p><h3>${regions.name}</h3><p>${regions.level}</p></div><dl class="account-facts"><div><dt>皮肤物品</dt><dd>${regions.skins}</dd></div><div><dt>待领取</dt><dd>${regions.rewards}</dd></div></dl></section>${regions.notice}${sections.join("")}${regions.empty}<section class="account-section"><div class="section-copy"><h3>待领取奖励</h3><span class="section-count">${regions.rewardGroups}</span><button class="text-button" type="button" data-navigate-suite="sweep">去领奖</button></div>${regions.rewardBody}</section><details class="capability-details"><summary>数据来源状态</summary><p>只读接口单独降级，不影响皮肤库存核验。</p><div class="capability-list">${regions.sources}</div></details>`;
        for (const card of content.querySelectorAll("[data-loot-collection-id]")) {
          const { lootCollectionKind, lootCollectionId } = card.dataset;
          card._lootMarkup = cardMarkup.get(lootCollectionId);
          window.deepLegendsCollectionNewItems?.decorate(card, "loot-" + lootCollectionKind, lootCollectionId);
        }
        for (const image of content.querySelectorAll(".loot-art img")) loadNextLootImage(image, true);
        window.deepLegendsGameIcons?.prepareImages?.(content);
        content._accountRegions = regions;
        content._accountMarkup = markup;
        content._accountRendered = payload;
      } else if (content._accountRendered !== payload) {
        content._accountRendered = null;
        const isCurrent = () => !state.destroyed && state.account === payload && content._accountMarkup === markup
          && state.status?.connected && collectionAccount === [state.status?.clientRegion, state.status?.serverId, state.status?.collectionAccount].join("|");
        reconcileAccountRegions(regions);
        reconcileAccountLoot(groups, sectionHTML, isCurrent, () => { content._accountRendered = payload; });
      }
    } catch (error) {
      if (error.name === "RequestCancelled" || state.destroyed || requestSeq !== state.accountRequestSeq) return;
      if (!el.accountContent._accountMarkup) state.accountLoaded = false;
      el.accountLiveState.textContent = "读取失败";
      el.accountLiveState.className = "state-chip failed";
      if (!el.accountContent._accountMarkup) renderPanelError(el.accountContent, "账户与物品读取失败", error.message, loadAccount);
    }
  }

  async function loadDiagnostics() {
    el.diagnosticsContent.innerHTML = '<p class="muted">正在读取核对详情…</p>';
    try {
      state.diagnostics = await api("/api/diagnostics", {}, "diagnostics");
      const data = state.diagnostics;
	  el.diagnosticLogMeta.textContent = `${formatFileSize(data.diagnosticLogBytes)} · ${formatNumber(data.diagnosticLogEvents)} 条事件`;
	  el.exportDiagnostics.toggleAttribute("aria-disabled", !data.diagnosticLogReady);
	  el.exportDiagnostics.setAttribute("download", diagnosticExportFilename());
	  const discovery = data.discovery || {};
      const rows = (data.ownershipSources || []).map((source) => {
        const evidenceCount = Number(source.evidenceCount || 0);
        const unknownCount = Number(source.unknownCount || 0);
        const count = `${formatNumber(source.count)} / ${formatNumber(source.rawOwnedCount || source.count)} / ${evidenceCount > 0 ? formatNumber(evidenceCount) : "—"} / ${formatNumber(source.variantCount)} / ${formatNumber(source.baseCount)} / ${formatNumber(unknownCount)} / ${formatNumber(source.rentalCount)} / ${formatNumber(source.freeToPlayCount)}`;
        return `<tr><td>${escapeHTML(source.path)}</td><td><span class="state-chip ${escapeHTML(source.state)}">${escapeHTML(sourceStateLabel(source.state))}</span></td><td>${count}</td><td>${escapeHTML(source.detail || "—")}</td></tr>`;
      }).join("");
      const capabilityRows = (data.capabilities || []).map((item) => `<tr><td>${escapeHTML(capabilityName(item.name))}</td><td><span class="state-chip ${escapeHTML(item.state)}">${escapeHTML(sourceStateLabel(item.state))}</span></td><td>${formatNumber(item.count)}</td><td>${escapeHTML(item.detail || "—")}</td></tr>`).join("");
	  el.diagnosticsContent.innerHTML = `<div class="audit-tables"><section><h3>客户端发现</h3><div class="stat-grid"><div class="stat"><span>探测结果</span><strong>${escapeHTML(discoveryResultLabel(discovery.result))}</strong></div><div class="stat"><span>探测方式</span><strong>${escapeHTML(discovery.method || "尚未探测")}</strong></div><div class="stat"><span>客户端进程</span><strong>${formatNumber(discovery.processCount)}</strong></div><div class="stat"><span>可读命令行</span><strong>${formatNumber(discovery.commandLineCount)}</strong></div><div class="stat"><span>凭据候选</span><strong>${formatNumber(discovery.credentialCandidates)}</strong></div><div class="stat"><span>接口探测失败</span><strong>${formatNumber(discovery.probeFailures)}</strong></div></div><p class="muted">${escapeHTML(discovery.detail || "尚未运行客户端探测")}${discovery.attemptAt ? ` · ${escapeHTML(formatDateTime(discovery.attemptAt))}` : ""}</p></section><section><h3>核对概览</h3><div class="stat-grid"><div class="stat"><span>快照状态</span><strong>${data.snapshotReady ? "完整" : "未通过"}</strong></div><div class="stat"><span>目录指纹</span><strong>${escapeHTML(shortHash(data.catalog?.fingerprint))}</strong></div><div class="stat"><span>普通 / 基础 / 英雄</span><strong>${formatNumber(Number(data.catalog?.skinCount || 0) - Number(data.catalog?.baseSkinCount || 0))} / ${formatNumber(data.catalog?.baseSkinCount)} / ${formatNumber(data.catalog?.championCount)}</strong></div><div class="stat"><span>奖池映射</span><strong>${formatNumber(data.poolMatched)} / ${formatNumber(data.poolTotal)}</strong></div><div class="stat"><span>读取耗时</span><strong>${formatNumber(data.lastDurationMs)} ms</strong></div><div class="stat"><span>LCU 凭据来源</span><strong>${escapeHTML(data.lcuSource || "未连接")}</strong></div><div class="stat"><span>更新方式</span><strong>${data.eventStream ? "自动更新" : "自动 / 手动更新"}</strong></div><div class="stat"><span>诊断日志</span><strong>${data.diagnosticLogReady ? "可导出" : escapeHTML(data.diagnosticLogError || "不可用")}</strong></div></div></section><section><h3>皮肤库存证据</h3><p class="muted">导出的本地日志会附带目录外、独立形态、租用与免费轮换 ID；只包含公开物品编号，不包含客户端令牌。</p><div class="table-scroll"><table class="data-table"><thead><tr><th>库存来源</th><th>状态</th><th>目录命中 / 原始拥有 / 核验 / 独立形态 / 基础 / 目录外 / 租用 / 免费</th><th>说明</th></tr></thead><tbody>${rows || '<tr><td colspan="4">尚无库存证据</td></tr>'}</tbody></table></div></section><section><h3>附加只读能力</h3><div class="table-scroll"><table class="data-table"><thead><tr><th>能力</th><th>状态</th><th>条数</th><th>说明</th></tr></thead><tbody>${capabilityRows || '<tr><td colspan="4">尚无能力状态</td></tr>'}</tbody></table></div></section></div>`;
    } catch (error) { renderPanelError(el.diagnosticsContent, "诊断信息读取失败", error.message, loadDiagnostics); }
  }

  async function loadHistory() {
    el.historyContent.innerHTML = '<p class="muted">正在读取本地历史…</p>';
    try {
      const payload = await api("/api/snapshots", {}, "history");
      state.history = payload.items || [];
      state.historyLoaded = true;
      if (!state.history.length) { el.historyContent.innerHTML = '<div class="empty-state"><strong>还没有历史快照</strong><p>完整核对成功后会自动保留最近 30 次结果。</p></div>'; return; }
      const rows = state.history.map((item) => {
        const snapshotID = encodeURIComponent(item.id);
        const exportOptions = ["json", "csv", "html"].map((format) => `<a href="/api/snapshots/${snapshotID}/export?format=${format}" download>${format.toUpperCase()}</a>`).join("");
        const capturedAt = formatDateTime(item.capturedAt);
        return `<tr><td>${escapeHTML(capturedAt)}</td><td>${escapeHTML(item.accountHash)}</td><td>${escapeHTML(item.poolName)} · ${escapeHTML(item.poolVersion)}</td><td>${formatNumber(item.ownedCount)}</td><td>${formatNumber(item.remainingCount)}</td><td class="table-actions-cell"><nav class="history-export-options" aria-label="导出 ${escapeHTML(capturedAt)} 的历史记录">${exportOptions}</nav></td></tr>`;
      }).join("");
      const options = state.history.map((item) => `<option value="${escapeHTML(item.id)}">${escapeHTML(formatDateTime(item.capturedAt))} · ${escapeHTML(item.accountHash)}</option>`).join("");
      el.historyContent.innerHTML = `<div class="history-actions"><label class="select-wrap"><span class="sr-only">起始快照</span><select id="diff-from">${options}</select></label><span class="muted">对比</span><label class="select-wrap"><span class="sr-only">目标快照</span><select id="diff-to">${options}</select></label><button id="run-diff" class="text-button" type="button">比较变化</button></div><div class="table-scroll"><table class="data-table"><thead><tr><th>时间</th><th>脱敏账号</th><th>奖池</th><th>已拥有</th><th>剩余</th><th>操作</th></tr></thead><tbody>${rows}</tbody></table></div><div id="diff-result"></div>`;
      const from = el.historyContent.querySelector("#diff-from");
      const to = el.historyContent.querySelector("#diff-to");
      if (state.history.length > 1) to.selectedIndex = 1;
      el.historyContent.querySelector("#run-diff").addEventListener("click", () => compareHistory(from.value, to.value));
    } catch (error) { state.historyLoaded = false; renderPanelError(el.historyContent, "历史读取失败", error.message, loadHistory); }
  }

  async function compareHistory(fromID, toID) {
    const target = el.historyContent.querySelector("#diff-result");
    if (!target || fromID === toID) { showToast("请选择两个不同的快照"); return; }
    target.innerHTML = '<p class="muted">正在比较…</p>';
    try {
      const diff = await api(`/api/snapshots/${encodeURIComponent(fromID)}/diff?against=${encodeURIComponent(toID)}`, {}, "history-diff");
      const groups = [["新增拥有", diff.addedOwned], ["不再拥有", diff.removedOwned], ["新增剩余", diff.newRemaining], ["不再剩余", diff.noLongerRemaining]];
      target.innerHTML = `<div class="diff-block"><h3>变化结果</h3><div class="diff-columns">${groups.map(([label, items]) => `<section><h3>${label} · ${formatNumber(items?.length || 0)}</h3><ul>${(items || []).map((skin) => `<li>${escapeHTML(skin.name)}${skin.championName ? ` · ${escapeHTML(skin.championName)}` : ""}</li>`).join("") || "<li>没有变化</li>"}</ul></section>`).join("")}</div></div>`;
    } catch (error) { target.innerHTML = `<div class="notice is-error"><div><strong>无法比较</strong><p>${escapeHTML(error.message)}</p></div></div>`; }
  }

  async function loadPools() {
    const requestSeq = (state.poolsRequestSeq || 0) + 1;
    state.poolsRequestSeq = requestSeq;
    if (!el.poolsContent._poolsMarkup) el.poolsContent.innerHTML = '<p class="muted">正在读取奖池清单…</p>';
    try {
      const payload = await api("/api/pools", {}, "pools");
      if (requestSeq !== state.poolsRequestSeq || state.destroyed) return;
      state.pools = payload.items || [];
      state.poolsLoaded = true;
      const pickerSignature = JSON.stringify(state.pools.map((pool) => [pool.id, pool.name, pool.entryCount, pool.selected]));
      if (pickerSignature !== el.poolPicker._poolsSignature) el.poolPicker.replaceChildren(...state.pools.map((pool) => {
        const option = new Option(`${pool.name} · ${formatNumber(pool.entryCount)} 款`, pool.id);
        option.selected = Boolean(pool.selected);
        return option;
      }));
      el.poolPicker._poolsSignature = pickerSignature;
      const pickerWrap = el.poolPicker.closest(".pool-picker-wrap");
      if (pickerWrap) pickerWrap.hidden = state.pools.length <= 1;
      const rows = state.pools.map((pool) => `<tr><td>${escapeHTML(pool.name)}${pool.builtIn ? ' <span class="state-chip">内置</span>' : ""}</td><td>${escapeHTML(pool.version || "—")}</td><td>${formatNumber(pool.entryCount)}</td><td class="table-actions-cell">${pool.selected ? '<span class="state-chip success">当前使用</span>' : `<button class="text-button select-pool" type="button" data-pool-id="${escapeHTML(pool.id)}">使用这份清单</button>`}</td></tr>`).join("");
      const markup = `<div class="table-scroll"><table class="data-table"><thead><tr><th>清单</th><th>版本</th><th>皮肤</th><th>操作</th></tr></thead><tbody>${rows}</tbody></table></div>`;
      if (markup !== el.poolsContent._poolsMarkup) {
        el.poolsContent.innerHTML = markup;
        el.poolsContent._poolsMarkup = markup;
        for (const button of el.poolsContent.querySelectorAll(".select-pool")) button.addEventListener("click", () => selectPool(button.dataset.poolId));
      }
      const activePage = el.poolPageTabs.find((tab) => tab.classList.contains("is-active"))?.dataset.poolPage;
      if (activePage === "history") {
        if (!state.historyLoaded) await loadHistory();
      } else if (activePage === "catalog" || !activePage) {
        await loadPoolCatalog();
      }
    } catch (error) { if (error.name === "RequestCancelled" || state.destroyed || requestSeq !== state.poolsRequestSeq) return; if (!el.poolsContent._poolsMarkup) { state.poolsLoaded = false; renderPanelError(el.poolsContent, "奖池读取失败", error.message, loadPools); } }
  }

  async function loadPoolCatalog() {
    state.poolError = "";
    if (!state.status?.connected || !state.status?.calculationOK) {
      state.poolItems = [];
      state.poolLoading = false;
      state.poolCatalogLoaded = false;
      state.poolCatalogSignature = "";
      renderPoolCatalog();
      return;
    }
    const requestSeq = (state.poolCatalogRequestSeq || 0) + 1;
    state.poolCatalogRequestSeq = requestSeq;
    const hadContent = state.poolCatalogLoaded === true;
    let shouldRender = !hadContent;
    state.poolLoading = true;
    if (!hadContent) renderPoolCatalog();
    else el.poolSkinGrid.setAttribute("aria-busy", "true");
    try {
      const payload = await api("/api/pool-skins", {}, "pool-skins", 15000);
      if (requestSeq !== state.poolCatalogRequestSeq || state.destroyed) return;
      const nextItems = Array.isArray(payload.items) ? payload.items : [];
      const signature = JSON.stringify(nextItems);
      shouldRender = !hadContent || state.poolRenderPending || !el.poolSkinGrid.querySelector(".skin-card") || signature !== state.poolCatalogSignature;
      state.poolItems = nextItems;
      state.poolCatalogSignature = signature;
      state.poolCatalogLoaded = true;
    } catch (error) {
      if (error.name === "RequestCancelled" || requestSeq !== state.poolCatalogRequestSeq) return;
      if (hadContent) {
        el.poolListMeta.textContent = "奖池刷新失败";
      } else {
        state.poolItems = [];
        state.poolError = error.message;
      }
    } finally {
      if (requestSeq === state.poolCatalogRequestSeq) {
        state.poolLoading = false;
        if (shouldRender) renderPoolCatalog();
        else el.poolSkinGrid.setAttribute("aria-busy", "false");
      }
    }
  }

  function visiblePoolItems() {
    const query = state.poolQuery.trim().toLocaleLowerCase("zh-CN");
    const items = state.poolItems.filter((skin) => {
      if (state.poolView === "owned" ? !skin.owned : skin.owned) return false;
      if (query && !`${skin.name} ${skin.championName || ""} ${skin.id}`.toLocaleLowerCase("zh-CN").includes(query)) return false;
      return state.poolQuality === "all" || poolRarityGroup(skin) === state.poolQuality;
    });
    items.sort((left, right) => {
      if (state.poolSort === "name") return localeCompare(left.name, right.name);
      if (state.poolSort === "champion") return localeCompare(left.championName, right.championName) || localeCompare(left.name, right.name);
      return comparePoolRarity(left, right);
    });
    return items;
  }

  function renderPoolCatalog() {
    cancelPoolRenderFrames();
    cancelDeferredImages(el.poolSkinGrid);
    stopHoverVideo();
    const generation = ++state.poolRenderGeneration;
    el.poolSkinGrid.setAttribute("aria-busy", String(state.poolLoading));
    el.poolSkinGrid.classList.remove("is-grouped");
    if (state.poolLoading) {
      el.poolListMeta.textContent = "正在整理奖池皮肤…";
      el.poolSkinGrid.classList.add('is-grouped');
      el.poolSkinGrid.innerHTML = renderCollectionSkeleton('all');
      return;
    }
    if (!state.status?.connected) {
      el.poolListMeta.textContent = "";
      el.poolSkinGrid.innerHTML = '<div class="gameplay-empty"><span aria-hidden="true">⬡</span><strong>等待英雄联盟客户端</strong><p>登录并进入大厅后，三合一奖池目录、清单上传与本地历史会自动开放。</p></div>';
      return;
    }
    if (!state.status?.calculationOK) {
      el.poolListMeta.textContent = "奖池正在准备";
      el.poolSkinGrid.innerHTML = '<div class="empty-state"><strong>奖池暂时不可用</strong><p>完成本次读取后会自动显示。</p></div>';
      return;
    }
    if (state.poolError) {
      el.poolListMeta.textContent = "奖池读取失败";
      el.poolSkinGrid.innerHTML = `<div class="empty-state"><strong>无法读取奖池目录</strong><p>${escapeHTML(state.poolError)}</p><button class="text-button pool-retry" type="button">重试</button></div>`;
      el.poolSkinGrid.querySelector(".pool-retry")?.addEventListener("click", loadPoolCatalog);
      return;
    }
    const visible = visiblePoolItems();
    const total = state.poolItems.filter((skin) => state.poolView === "owned" ? skin.owned : !skin.owned).length;
    el.poolListMeta.textContent = `${state.poolView === "owned" ? "已拥有" : "未拥有"} ${formatNumber(visible.length)} 款${visible.length !== total ? ` · 共 ${formatNumber(total)} 款` : ""}`;
    el.poolSkinGrid.replaceChildren();
    if (!visible.length) {
      el.poolSkinGrid.innerHTML = '<div class="empty-state"><strong>没有符合条件的皮肤</strong><p>可以调整搜索或品质筛选。</p></div>';
      return;
    }
    el.poolSkinGrid.classList.add("is-grouped");
    const groups = new Map();
    for (const skin of visible) {
      const name = qualityLabels[poolRarityGroup(skin)] || "未分级";
      if (!groups.has(name)) groups.set(name, []);
      groups.get(name).push(skin);
    }
    const displayOrder = Array.from(groups.values()).flat();
    const tasks = [];
    for (const [name, skins] of groups) {
      const section = document.createElement("section");
      section.className = "champion-group rarity-group";
      section.innerHTML = `<header class="champion-heading"><div><h2>${escapeHTML(name)}</h2><span>${formatNumber(skins.length)} 款</span></div></header><div class="champion-skins"></div>`;
      const grid = section.querySelector(".champion-skins");
      el.poolSkinGrid.append(section);
      for (const skin of skins) tasks.push(() => grid.append(makeSkinCard(skin, { locked: !skin.owned, poolState: !skin.owned, detailItems: displayOrder })));
    }
    state.poolRenderPending=false;state.poolRenderInterrupted=false;
    runRenderTasks(tasks, generation, "poolRenderGeneration");
    window.reportFlowDiagnostic?.("pool_render_client","render",{view:state.poolView,item_count:visible.length,rendered_cards:visible.length,reason:"catalog-or-invalidated"});
  }

  async function selectPool(id) {
    try {
      showToast("正在切换奖池");
      await api("/api/pools/select", { method: "POST", body: JSON.stringify({ id }) }, "pool-select");
      showToast("奖池已切换，正在重新读取");
      await refreshStatus(true);
      await loadPools();
    } catch (error) { showToast(error.message); }
  }

  function renderRiotKeySettings(data) {
    if (el.settingRiotKeyState) el.settingRiotKeyState.textContent = ["embedded", "relay"].includes(data.source) && !["invalid","cooldown"].includes(data.status) ? "使用内置服务" : { cooldown:"内置服务冷却中", configured: "已配置", unverified:"已保存，暂未验证", unconfigured: "未配置", invalid: "无效" }[data.status] || "未配置";
    el.settingRiotKeyState?.classList?.toggle("is-warning", data.status === "cooldown");
    el.settingRiotKeyState?.classList?.toggle("is-danger", data.status === "invalid");
    state.riotHasUserKey=data.hasUserKey ?? ["user","personal"].includes(data.source);
    if(el.settingRiotKeyInput)el.settingRiotKeyInput.placeholder=state.riotHasUserKey?"已保存，粘贴新的 Key 可替换":"粘贴 Riot API Key";
    if(el.settingRiotKeyClear)el.settingRiotKeyClear.disabled=!state.riotHasUserKey;
  }
  async function loadRiotKeySettings() {
    if (!el.settingRiotKeyState || state.riotKeyPending) return;
    try { renderRiotKeySettings(await api("/api/riot-key", {}, "riot-key-status", 10000)); }
    catch (error) { if (error.name !== "RequestCancelled") { el.settingRiotKeyState.textContent="读取失败"; el.settingRiotKeyState.classList?.remove("is-warning"); el.settingRiotKeyState.classList?.add("is-danger"); showToast("Riot Key 状态读取失败"); } }
  }
  async function saveRiotKeySettings(clear = false) {
    if (state.riotKeyPending) return;
    state.riotKeyPending = true;
    el.settingRiotKeySave.disabled = el.settingRiotKeyClear.disabled = true;
    try {
      const data = await api("/api/riot-key", clear ? { method: "DELETE" } : { method: "POST", body: JSON.stringify({ key: el.settingRiotKeyInput.value }) }, "riot-key-save", 10000);
      renderRiotKeySettings(data);
      el.settingRiotKeyInput.value = "";
      el.settingRiotKeyInput.type = "password";
      el.settingRiotKeyReveal.setAttribute("aria-pressed", "false");
      el.settingRiotKeyReveal.setAttribute("aria-label", "显示 Riot Key");
      if (data.result !== "invalid") window.dispatchEvent(new CustomEvent("deep-legends:riot-key-updated"));
    } catch (error) { if (error.name !== "RequestCancelled") showToast(error.message); }
    finally { state.riotKeyPending = false; el.settingRiotKeySave.disabled=false;el.settingRiotKeyClear.disabled=!state.riotHasUserKey; }
  }
  el.settingRiotKeySave?.addEventListener("click", () => void saveRiotKeySettings());
  el.settingRiotKeyClear?.addEventListener("click", () => void saveRiotKeySettings(true));
  el.settingRiotKeyReveal?.addEventListener("click", () => {
    const reveal = el.settingRiotKeyInput.type === "password";
    el.settingRiotKeyInput.type = reveal ? "text" : "password";
    el.settingRiotKeyReveal.setAttribute("aria-pressed", String(reveal));
    el.settingRiotKeyReveal.setAttribute("aria-label", reveal ? "隐藏 Riot Key" : "显示 Riot Key");
  });

  async function loadPrivacy() {
    el.privacyContent.innerHTML = '<p class="muted">正在读取隐私说明…</p>';
    try {
      const data = await api("/api/privacy", {}, "privacy");
      el.privacyContent.innerHTML = [data.localOnly ? "仅在本机处理" : "包含公开数据查询", data.requiresPassword ? "需要账号密码" : "不需要账号密码", data.uploadsData ? "上传收藏" : "不上传收藏"].map(text => `<span class="settings-fact status-text">${escapeHTML(text)}</span>`).join("");
    } catch (_) {
      el.privacyContent.innerHTML = '<button class="text-button status-text is-danger" type="button">读取失败 · 重试</button>';
      el.privacyContent.querySelector("button").addEventListener("click", loadPrivacy);
    }
  }

  function renderPanelError(container, title, message, retry) {
    container.innerHTML = `<div class="empty-state"><strong>${escapeHTML(title)}</strong><p>${escapeHTML(message)}</p><button class="text-button panel-retry" type="button">重试</button></div>`;
    container.querySelector(".panel-retry")?.addEventListener("click", retry);
  }

  function activateTab(tab, tabs, activate) {
    for (const item of tabs) {
      const active = item === tab;
      item.classList.toggle("is-active", active);
      item.setAttribute("aria-selected", String(active));
      item.tabIndex = active ? 0 : -1;
    }
    activate(tab);
  }

  function setupTabKeyboard(tabs) {
    for (const tab of tabs) tab.addEventListener("keydown", (event) => {
      if (!["ArrowLeft", "ArrowRight", "ArrowUp", "ArrowDown", "Home", "End"].includes(event.key)) return;
      event.preventDefault();
      const current = tabs.indexOf(tab);
      const forward = event.key === "ArrowRight" || event.key === "ArrowDown";
      const next = event.key === "Home" ? 0 : event.key === "End" ? tabs.length - 1 : (current + (forward ? 1 : -1) + tabs.length) % tabs.length;
      tabs[next].focus();
      tabs[next].click();
    });
  }

  // Restore scroll repeatedly while async content grows, within the bounded restore budget.
  function restoreSectionScroll(name) {
    if (name === "overview") return; // player workspace owns its scroll
    const sectionScrollRestoreBudget = 2000;
    if(name==="favorites"){el.appScroll.scrollTo({top:0,behavior:"instant"});return;}
    const target = Number(state.sectionScroll[name] || 0);
    el.appScroll.scrollTo({ top: target, behavior: "instant" });
    if (target <= 0) return;
    const deadline = Date.now() + sectionScrollRestoreBudget;
    let cancelled = false, observer = null, timer = 0;
    const events = ["wheel", "touchstart", "keydown", "pointerdown"];
    const stop = () => {
      cancelled = true;
      observer?.disconnect();
      clearTimeout(timer);
      for (const type of events) window.removeEventListener(type, stop);
    };
    const apply = () => {
      if (cancelled || state.destroyed || state.section !== name || Date.now() > deadline) { stop(); return; }
      el.appScroll.scrollTo({ top: target, behavior: "instant" });
      if (Math.abs(el.appScroll.scrollTop - target) <= 1) stop();
    };
    for (const type of events) window.addEventListener(type, stop, { once: true, passive: true });
    if ("ResizeObserver" in window) {
      observer = new ResizeObserver(apply);
      // Observe content, not the fixed-height viewport, to see skeleton growth.
      for (const child of el.appScroll.children) observer.observe(child);
    }
    timer = setTimeout(stop, sectionScrollRestoreBudget);
    requestAnimationFrame(apply);
  }

  function resetCollectionReturn() {
    state.sectionScroll.favorites=0;
    stopHoverVideo();closeRarityMenu();closeSortMenu();
    for(const trigger of document.querySelectorAll('.native-select-menu [aria-expanded="true"]'))closeNativeSelectMenu(trigger.closest('.native-select-menu'));
    for(const panel of document.querySelectorAll('.global-tooltip,.match-tags-popover'))panel.hidden=true;
    for(const root of document.querySelectorAll('#favorites-panel .chroma-stack-cards,.chroma-stack-cards'))root.scrollLeft=0;
  }

  function activateSection(name) {
    const tab = el.sectionTabs.find((item) => item.dataset.section === name);
    const standalonePanels = {
      "pro-players": document.getElementById("pro-players-panel"),
      ladder: document.getElementById("ladder-panel"),
      "game-center": document.getElementById("game-center-panel"),
    };
    const standalone = standalonePanels[name] || null;
    if (!tab && !standalone) return;
    window.dispatchEvent(new CustomEvent("deep-legends:before-section"));
    const previousSection = state.section, gc = name === "game-center";
    if (gc && previousSection !== name) state.gc_prev = previousSection;
    if(name==="favorites" && previousSection!==name)resetCollectionReturn();
    if (previousSection === "settings" && name !== "settings") resetDiagnosticsExport();
    if (previousSection !== name) state.sectionScroll[previousSection] = el.appScroll.scrollTop;
    if (name !== "favorites" && state.section === "favorites") {
      cancelRenderFrames();
      cancelPoolRenderFrames();
      el.grid.replaceChildren();el.poolSkinGrid?.replaceChildren();state.poolCatalogSignature="";state.poolRenderPending=true;state.poolRenderInterrupted=true;state.renderedSignature="";delete el.grid._collectionRenderKey;state.collectionRenderPending=true;
      state.renderGeneration += 1;
      state.poolRenderGeneration += 1;
      cancelDeferredImages(el.grid);
      // Cancel hidden pool images with collection requests.
      cancelDeferredImages(el.poolSkinGrid);
      stopHoverVideo();
    }
    state.section = name;
    applySidebar();
    const sectionTitles = { ladder: ["天梯榜", ""], "pro-players": ["职业选手", "一队选手 · 公开韩服账号"], "game-center": ["游戏中心", "峡谷微操与反应训练"], overview: ["总览", "召唤师生涯与最近对局"], champions: ["英雄", "韩服梯度、符文与构建推荐"], live: ["对局", "实时队伍与赛前配置"], favorites: ["收藏", "皮肤、物品与三合一奖池"], suite: ["工具", "自动 · 维护 · 生涯 · 领奖 · 征召"], settings: ["设置", "显示、对局行为与隐私"] };
    const title = sectionTitles[name] || ["Deep Legends", "战绩 · 英雄 · 对局 · 收藏"];
    el.currentSectionTitle.textContent = title[0];
    el.topbarSubtitle.textContent = title[1];
    el.pageIntro.hidden = name !== "favorites";
    const applyPanels = () => {
      if (standalone) {
        for (const item of el.sectionTabs) {
          item.classList.remove("is-active");
          item.setAttribute("aria-selected", "false");
          item.tabIndex = item.dataset.section === "overview" ? 0 : -1;
        }
        for (const panel of el.sectionPanels) panel.hidden = panel !== standalone;
      } else {
        activateTab(tab, el.sectionTabs, (selected) => {
          for (const panel of el.sectionPanels) panel.hidden = panel.id !== selected.getAttribute("aria-controls");
        });
      }
      const b = document.getElementById("game-center-button"); b?.classList.toggle("is-active", gc); b?.setAttribute("aria-pressed", String(gc));
      if (previousSection !== name) restoreSectionScroll(name);
      window.dispatchEvent(new CustomEvent("deep-legends:section", { detail: { name } }));
    };
    // Snapshotting a large collection/match DOM delays the navigation callback
    // itself. Switch panels synchronously; never photograph the outgoing page.
    applyPanels();
    void window.deepLegendsSections?.activate(name);
    if (name === "favorites") {
      const fresh = previousSection !== "favorites";
      if (fresh) resetPoolControls();
      activateFavoritesPage(fresh ? "collection" : state.favoritesPage, fresh);
    }
    if (name === "settings") {
      if (previousSection !== "settings") activateSettingsPage("appearance");
      loadPrivacy();
      void loadRiotKeySettings();
      void loadChampionNetworkStatus();
      loadDiagnostics();
    }
    if (state.status) renderNotice(state.status);
    if (state.status) renderLaunchpad();
  }

  // 游戏中心
  const gc_toggle = (back) => activateSection(state.section === "game-center" ? state.gc_prev || "overview" : back ? "" : "game-center");
  window.addEventListener("deep-legends:navigate", (event) => {
    if (event.detail?.action === "back-from-game-center") return gc_toggle(1);
    const name = event.detail?.section;
	if (name) {
	  activateSection(name);
	  if (name === "settings" && event.detail?.page) activateSettingsPage(event.detail.page);
    if (name === "settings" && event.detail?.focus === "riot-key") el.settingRiotKeyInput?.focus();
	}
  });

  // Links from collection must work before the tools module has ever loaded.
  document.addEventListener("click", (event) => {
    const link = event.target.closest("[data-navigate-suite]");
    if (link) window.dispatchEvent(new CustomEvent("deep-legends:navigate", { detail: { section: "suite", tab: link.dataset.navigateSuite || "watch" } }));
  });
  document.getElementById("pro-players-return")?.addEventListener("click", () => activateSection("pro-players"));
  document.getElementById("ladder-return")?.addEventListener("click", () => activateSection("ladder"));
  window.addEventListener("deep-legends:game-center-back", gc_toggle);
  document.getElementById("game-center-button")?.addEventListener("click", () => gc_toggle());
  document.addEventListener("click", (event) => {
    const section = event.target.closest("[data-kr-section]")?.dataset.krSection;
    if (section && section !== state.section) {
      activateSection(section);
      document.getElementById(`${section}-title`)?.focus({ preventScroll: true });
    }
  });
  let openFriendsFromLink = false;
  function openPendingFriendsLink() {
    if (openFriendsFromLink && state.status?.connected) {
      openFriendsFromLink = false;
      queueMicrotask(() => document.getElementById("friends-toggle")?.click());
    }
  }
  window.addEventListener("deep-legends:status", (event) => {
    if (!event.detail?.connected) return;
    if (window.deepLegendsFriendsReady) openPendingFriendsLink();
    else {
      const task = window.deepLegendsSections?.load("friends");
      if (task) void task.then(openPendingFriendsLink).catch(() => {});
    }
  });
  function activateSectionLink() {
    const name = new URLSearchParams(location.search).get("section") || location.hash.slice(1);
    if (name === "friends") {
      const toggle = document.getElementById("friends-toggle");
      if (toggle?.disabled) openFriendsFromLink = true;
      else toggle?.click();
    }
    else if (name) activateSection(name);
  }
  window.addEventListener("hashchange", activateSectionLink);
  if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", activateSectionLink, { once: true });
  else Promise.resolve().then(activateSectionLink);

  // 总览页切换玩家页签时同步启动入口卡的可见性（只对当前召唤师展示）。
  window.addEventListener("deep-legends:overview-tab", (event) => {
    state.overviewTabIsCurrent = Boolean(event.detail?.current);
    state.overviewGroup = event.detail?.group || "players";
    if (state.status) renderLaunchpad();
  });

  window.addEventListener("deep-legends:overview-ready", () => {
    if (!state.lastClientLaunchAt || !state.status?.connected) return;
    state.lastClientLaunchAt = 0;
    void api("/api/client-launch-overview-ready", { method: "POST" }, "launch-overview-ready").catch(() => {});
  });

  // 离开收藏页后还原奖池子页的全部页签与筛选项（不触发数据加载）。
  function resetPoolControls() {
    state.poolView = "owned";
    state.poolQuery = "";
    state.poolQuality = "all";
    state.poolSort = "rarity";
    el.poolSearch.value = "";
    el.poolQuality.value = "all";
    el.poolSort.value = "rarity";
    const ownedTab = el.poolViewTabs.find((item) => item.dataset.poolView === "owned");
    if (ownedTab) activateTab(ownedTab, el.poolViewTabs, () => {});
    const catalogTab = el.poolPageTabs.find((item) => item.dataset.poolPage === "catalog");
    if (catalogTab) activateTab(catalogTab, el.poolPageTabs, () => {
      el.poolCatalogPanel.hidden = false;
      el.poolUploadPanel.hidden = true;
      el.poolHistoryPanel.hidden = true;
    });
  }

  function activateFavoritesPage(name, returning = false) {
    const tab = el.favoritesTabs.find((item) => item.dataset.favoritesPage === name);
    if (!tab) return;
    if (state.status) updateWorkspaceAvailability(state.status);
    const previous = state.favoritesPage;
    if (previous !== name) {
      cancelRenderFrames();
      cancelPoolRenderFrames();
      el.grid.replaceChildren();el.poolSkinGrid?.replaceChildren();state.poolCatalogSignature="";state.poolRenderPending=true;state.poolRenderInterrupted=true;state.renderedSignature="";delete el.grid._collectionRenderKey;state.collectionRenderPending=true;
      state.renderGeneration += 1;
      state.poolRenderGeneration += 1;
      cancelDeferredImages(el.grid);
      // Cancel pool requests on collection subpage changes.
      cancelDeferredImages(el.poolSkinGrid);
      stopHoverVideo();
    }
    state.favoritesPage = name;
    activateTab(tab, el.favoritesTabs, (selected) => {
      for (const panel of [el.favoritesCollectionPanel, el.favoritesAccountPanel, el.favoritesPoolsPanel, el.favoritesFacadePanel]) panel.hidden = panel.id !== selected.getAttribute("aria-controls");
    });
    const subtitles = { collection: "皮肤与炫彩收藏", account: "账户、战利品与待领取奖励", pools: "奖池目录、清单上传与本地历史", "facade-collection": "头像与旗帜目录" };
    if (state.section === "favorites") el.topbarSubtitle.textContent = subtitles[name] || "收藏工具";
    el.pageIntro.hidden = state.section !== "favorites";
    if (name === "collection" && (returning || previous !== "collection")) {
      if (returning || previous !== "collection") {
        const ownedTab = el.viewTabs.find((item) => item.dataset.view === "owned");
        resetCollectionControls("owned");
        if (ownedTab) activateTab(ownedTab, el.viewTabs, () => {});
      }
      triggerCollectionRescanIfDirty();
      loadSkins(false);
    }
    if (name === "account" && !state.accountLoaded) loadAccount();
    if (name === "pools") {
      if (!state.poolsLoaded) loadPools();
      else if (state.poolRenderInterrupted || state.poolRenderPending) renderPoolCatalog();
    }
    if (name === "facade-collection") window.deepLegendsFavoritesFacade?.activate?.();
    if (state.status) renderNotice(state.status);
  }

  function resetCollectionControls(view) {
    state.view = view;
    state.query = "";
    state.qualitySelections.clear();
    state.sort = ["all", "chromas"].includes(view) ? "mastery" : "acquired";
    state.descending = defaultDescending(state.sort);
    state.acquisitionAvailable = null;
    state.acquisitionFallback = false;
    state.showUnownedChromas = true;
    state.showPrestigeChromas = true;
    el.search.value = "";
    el.showUnownedChromas.checked = true;
    el.showPrestigeChromas.checked = true;
    el.grid.classList.remove("hide-unowned");
    el.rarityMenu.hidden = true;
    el.rarityButton.setAttribute("aria-expanded", "false");
    updateQualityMenu();
    configureSortControls();
  }

  function triggerCollectionRescanIfDirty() {
    if (document.hidden || state.section !== "favorites" || Date.now() - (state.collectionRescanAt ?? -Infinity) < 60000) return false;
    if (!state.status?.connected || !state.status?.snapshotReady || state.status?.syncing || !state.status?.collectionDirty || state.collectionRescanInFlight || state.collectionEnsureInFlight) return false;
    state.collectionRescanAt = Date.now();
    state.collectionRescanInFlight = true;
    state.collectionRequestAt = Date.now();
    state.collectionRequestAttempt = state.status.lastAttempt;
    void api("/api/refresh?source=dirty_rescan", { method: "POST" }, "collection-rescan").catch((error) => {
      state.collectionRescanInFlight = false;
      if (error.name !== "RequestCancelled") showToast(`收藏后台补刷未启动：${error.message}`);
    });
    return true;
  }

  function activateSettingsPage(name) {
    const tab = el.settingsTabs.find((item) => item.dataset.settingsPage === name);
    if (!tab) return;
    if (state.settingsPage === "privacy" && name !== "privacy") resetDiagnosticsExport();
    if (name === "app") { savePreference("settings-app-seen", "true"); void window.deepLegendsPreferenceStorage?.flush?.(); document.querySelector(".settings-new-dot")?.setAttribute("hidden", ""); }
    state.settingsPage = name;
    activateTab(tab, el.settingsTabs, (selected) => {
      for (const panel of el.settingsPanels) panel.hidden = panel.id !== selected.getAttribute("aria-controls");
    });
  }

  function configureSortControls() {
    const allView = state.view === "all";
    const chromaView = state.view === "chromas";
    const options = chromaView
      ? [["mastery", "按英雄熟练度排序"], ["rarity", "按品质排序"], ["chromaCount", "按炫彩数量排序"], ["acquired", "按获取时间排序"]]
      : allView
      ? [["mastery", "按熟练度排序"], ["skinCount", "按皮肤数量排序"], ["champion", "按英雄名排序"], ["rarity", "按品质排序"], ["acquired", "按获取时间排序"]]
      : [["acquired", "按获取时间排序"], ["champion", "按英雄排序"], ["name", "按皮肤名排序"], ["rarity", "按品质排序"], ["id", "按皮肤 ID 排序"]];
    if (!options.some(([value]) => value === state.sort)) {
      state.sort = allView || chromaView ? "mastery" : "acquired";
    }
    el.sort.replaceChildren(...options.map(([value, label]) => {
      const option = new Option(value === "acquired" && state.acquisitionAvailable === false ? `${label}（客户端未提供）` : label, value);
      option.disabled = value === "acquired" && state.acquisitionAvailable === false;
      return option;
    }));
    el.sort.value = state.sort;
    el.sortMenu.replaceChildren(...options.map(([value, label]) => {
      const button = document.createElement("button");
      button.type = "button";
      button.role = "menuitemradio";
      button.dataset.sort = value;
      button.disabled = value === "acquired" && state.acquisitionAvailable === false;
      button.setAttribute("aria-checked", String(value === state.sort));
      button.textContent = button.disabled ? `${label}（客户端未提供）` : label;
      return button;
    }));
    el.sortLabel.textContent = options.find(([value]) => value === state.sort)?.[1] || "选择排序方式";
    el.sortMenu.hidden = true;
    el.sortButton.setAttribute("aria-expanded", "false");
    el.sortDirection.hidden = allView && !["acquired", "rarity"].includes(state.sort);
    el.chromaUnownedControl.hidden = !chromaView;
    el.chromaPrestigeControl.hidden = !chromaView;
    el.sortDirection.textContent = state.descending ? "降序" : "升序";
    el.sortDirection.setAttribute("aria-pressed", String(state.descending));
  }

  function defaultDescending(sort) {
    return ["acquired", "rarity", "mastery", "skinCount", "chromaCount"].includes(sort);
  }

  // 可选主题：除自动与浅色外都是深色系配色，颜色全部由 CSS 变量控制。
  // 背景保持中性深色，主题色只体现在主色与选中态上。
  const THEME_OPTIONS = ["auto", "light", "dark", "azure", "emerald", "violet", "crimson", "aurora", "oled"];
  const THEME_BACKGROUNDS = { light: "#ffffff", dark: "#0B0E14", azure: "#0A0F16", emerald: "#0B0E12", violet: "#0C0D14", crimson: "#0E0C0D", aurora: "#0A0F12", oled: "#000000" };

  // Auto zoom uses 1920×900, quantized to 1% within 1–2.
  const UI_SCALE_STEPS = [0.9, 1, 1.1, 1.25, 1.4, 1.5, 1.75, 2];
  const UI_SCALE_BASE_WIDTH = 1920;
  const UI_SCALE_BASE_HEIGHT = 900;
  const UI_SCALE_MIN = 1;
  const UI_SCALE_MAX = 2;
  let uiScaleReady = false;
  let uiScaleRevision = 0;
  let appliedUiScale = 0;
  let sidebarOverride = null;
  let uiScaleFrame = 0;
  let uiScaleResizeTimer = 0;

  function autoUiScale(width = window.innerWidth, height = window.innerHeight) {
    const raw = Math.min(Number(width) / UI_SCALE_BASE_WIDTH, Number(height) / UI_SCALE_BASE_HEIGHT);
    if (!Number.isFinite(raw)) return 1;
    return Math.min(UI_SCALE_MAX, Math.max(UI_SCALE_MIN, Math.round(raw * 100) / 100));
  }

  function preferredUiScale() {
    let stored = preference("ui-scale", "auto");
    if(["2.25","2.5"].includes(stored)){stored="2";savePreference("ui-scale",stored);}
    const fixed = Number(stored);
    return stored !== "auto" && UI_SCALE_STEPS.includes(fixed) ? fixed : 0;
  }

  function applyUiScale() {
    const fixed = preferredUiScale();
    const scale = fixed || autoUiScale();
    const fields={mode:fixed?'fixed':'auto',multiplier:scale,windowWidth:window.innerWidth,windowHeight:window.innerHeight,screenWidth:window.screen.width,screenHeight:window.screen.height,devicePixelRatio:window.devicePixelRatio};
    const signature=JSON.stringify(fields);
    if(state.zoomDiagnosticSignature!==signature && window.reportFlowDiagnostic){state.zoomDiagnosticSignature=signature;window.reportFlowDiagnostic('ui_zoom_state','applied',fields);}
    if (scale === appliedUiScale) { applySidebar(); return scale; }
    appliedUiScale = scale;
    document.documentElement.style.setProperty("--ui-zoom", String(scale));
    document.documentElement.dataset.uiScale = String(scale);
    sidebarOverride = null;
    applySidebar();
    window.desktopScale?.applied?.(scale);
    renderUiScaleAutoLabel();
    return scale;
  }

  function scheduleUiScale() {
    clearTimeout(uiScaleResizeTimer);
    if (!preferredUiScale()) {
      // Settle automatic zoom after resizing.
      uiScaleResizeTimer = setTimeout(() => { uiScaleResizeTimer = 0; applyUiScale(); }, 150);
      return;
    }
    if (uiScaleFrame) return;
    uiScaleFrame = requestAnimationFrame(() => { uiScaleFrame = 0; applyUiScale(); });
  }

  function renderUiScaleAutoLabel() {
    const select = el.settingUiScale;
    const autoOption = select?.querySelector('option[value="auto"]');
    if (!autoOption) return;
    autoOption.textContent = preferredUiScale() ? "自动" : `自动（当前 ${Math.round(appliedUiScale * 100)}%）`;
    if (select.value === "auto") syncNativeSelectMenu(select);
  }

  function renderUiScaleSetting() {
    const select = el.settingUiScale;
    if (!select) return;
    let stored = preference("ui-scale", "auto");
    if(["2.25","2.5"].includes(stored)){stored="2";savePreference("ui-scale",stored);}
    select.value = [...select.options].some((option) => option.value === stored) ? stored : "auto";
    applyUiScale();
    renderUiScaleAutoLabel();
    syncNativeSelectMenu(select);
    if (uiScaleReady) window.desktopScale?.set?.(select.value === "auto" ? "auto" : "fixed", select.value === "auto" ? undefined : Number(select.value));
  }

  // 桌面外壳持久化的档位优先于 localStorage：后端端口每次启动都变，
  // localStorage 跟着 origin 一起丢，只靠它会把用户锁定的固定档退回自动。
  function receiveUiScale(payload) {
    const select = el.settingUiScale;
    if (!select || !payload || !["auto", "fixed"].includes(payload.mode)) return;
    const value = payload.mode === "auto" ? "auto" : String([2.25,2.5].includes(Number(payload.value)) ? 2 : payload.value);
    if (![...select.options].some((option) => option.value === value)) return;
    savePreference("ui-scale", value);
    select.value = value;
    applyUiScale();
    renderUiScaleAutoLabel();
    syncNativeSelectMenu(select);
  }

  async function setupUiScaleSetting() {
    // The desktop file owns migration in the shell. Direct browser previews
    // have an independent origin preference and migrate that preference once.
    if (!window.desktopScale && preference("ui-scale-default-auto", "") !== "1") {
      savePreference("ui-scale", "auto");
      savePreference("ui-scale-default-auto", "1");
      renderUiScaleSetting();
    }
    applyUiScale();
    window.addEventListener("resize", scheduleUiScale, { passive: true });
    window.addEventListener("deep-legends:dispose", () => { clearTimeout(uiScaleResizeTimer); cancelAnimationFrame(uiScaleFrame); }, { once:true });
    if (!window.desktopScale || !el.settingUiScale) return;
    const unsubscribe = window.desktopScale.onChanged?.(receiveUiScale);
    window.addEventListener("deep-legends:dispose", () => unsubscribe?.(), { once: true });
    const revision = uiScaleRevision;
    try {
      const stored = await window.desktopScale.get?.();
      if (revision === uiScaleRevision) receiveUiScale(stored);
    } catch (_) { /* Use the local preference when the bridge cannot read. */ }
    uiScaleReady = true;
    renderUiScaleSetting();
  }

  function applyAppearance() {
    const stored = preference("theme", "dark");
    const theme = THEME_OPTIONS.includes(stored) ? stored : "dark";
    const density = preference("density", "comfortable");
    const now = new Date();
    const effectiveTheme = resolvedTheme(theme, now);
    document.documentElement.dataset.theme = effectiveTheme;
    try { localStorage.setItem("deep-legends-appearance-v1", JSON.stringify({theme:effectiveTheme,density})); } catch (_) {}
    document.querySelector('meta[name="theme-color"]')?.setAttribute("content", THEME_BACKGROUNDS[effectiveTheme] || "#0B0E14");
    // 桌面外壳只区分明暗两种标题栏。
    window.desktopTheme?.setTheme?.(effectiveTheme === "light" ? "light" : "dark");
    clearTimeout(state.themeTimer);
    if (theme === "auto") {
      const nextBoundary = new Date(now);
      if (now.getHours() < 6) nextBoundary.setHours(6, 0, 0, 0);
      else if (now.getHours() < 18) nextBoundary.setHours(18, 0, 0, 0);
      else { nextBoundary.setDate(nextBoundary.getDate() + 1); nextBoundary.setHours(6, 0, 0, 0); }
      state.themeTimer = setTimeout(() => applyAppearance(), Math.max(1000, nextBoundary.getTime() - now.getTime() + 250));
    }
    document.documentElement.dataset.density = density;
    if (el.settingTheme) el.settingTheme.value = theme;
    el.densityToggle.textContent = density === "compact" ? "切换为舒适" : "切换为紧凑";
    el.densityToggle.setAttribute("aria-pressed", String(density === "compact"));
    renderUiScaleSetting();
  }

  function resolvedTheme(theme, date = new Date()) {
    if (theme !== "auto") return theme;
    const hour = date.getHours();
    return hour >= 6 && hour < 18 ? "light" : "dark";
  }

  function sidebarConstraint() {
    const width = document.querySelector(".app-frame")?.clientWidth || window.innerWidth;
    const scale = Number(document.documentElement.dataset.uiScale) || 1;
    const narrow = width <= 820 || state.section === "settings" && width <= 1000;
    return { forced: scale >= 1.5 || narrow, key: String(scale) + ":" + narrow };
  }
  function applySidebar() {
    const constraint = sidebarConstraint();
    if (sidebarOverride && sidebarOverride.key !== constraint.key) sidebarOverride = null;
    const collapsed = sidebarOverride ? sidebarOverride.collapsed : constraint.forced || preference("sidebar", "expanded") === "collapsed";
    document.documentElement.dataset.sidebar = collapsed ? "collapsed" : "expanded";
    el.sidebarToggle.setAttribute("aria-expanded", String(!collapsed));
    el.sidebarToggle.setAttribute("aria-label", collapsed ? "展开侧边栏" : "收起侧边栏");
    el.sidebarToggle.dataset.tooltip = collapsed ? "展开侧边栏" : "收起侧边栏";
    el.settingsSidebarToggle.textContent = collapsed ? "展开侧边栏" : "收起侧边栏";
    document.querySelector(".topbar")?.dispatchEvent(new window.Event("topbar-layout"));
  }
  function toggleSidebar() {
    const constraint = sidebarConstraint();
    const collapsed = document.documentElement.dataset.sidebar !== "collapsed";
    if (constraint.forced) sidebarOverride = { key: constraint.key, collapsed };
    else savePreference("sidebar", collapsed ? "collapsed" : "expanded");
    applySidebar();
  }

  function toggleDensity() {
    savePreference("density", preference("density", "comfortable") === "compact" ? "comfortable" : "compact");
    applyAppearance();
  }

  function renderShareDirectorySetting(directory, available = true) {
    const value = String(directory || "").trim();
    el.settingShareDirectory.textContent = available ? (value || "首次生成时选择") : "仅桌面客户端可设置";
    if (value) el.settingShareDirectory.dataset.tooltip = value;
    else delete el.settingShareDirectory.dataset.tooltip;
    el.settingShareDirectoryChange.disabled = !available;
    el.settingShareDirectoryChange.querySelector("span").textContent = value ? "更改位置" : "选择位置";
  }

  async function setupShareDirectorySetting() {
    const bridge = window.desktopShare;
    if (!bridge?.getSaveDirectory || !bridge?.chooseSaveDirectory) {
      renderShareDirectorySetting("", false);
      return;
    }
    try {
      const result = await bridge.getSaveDirectory();
      renderShareDirectorySetting(result?.directory || "");
    } catch (error) {
      renderShareDirectorySetting("", false);
      showToast(error?.message || "导出位置读取失败");
    }
  }

  window.desktopShare?.onDirectoryChanged?.((value) => renderShareDirectorySetting(value?.directory || ""));

  window.addEventListener("deep-legends:share-directory-changed", (event) => {
    renderShareDirectorySetting(event.detail?.directory || "");
  });

  async function changeShareDirectory() {
    const bridge = window.desktopShare;
    if (!bridge?.chooseSaveDirectory || el.settingShareDirectoryChange.disabled) return;
    el.settingShareDirectoryChange.disabled = true;
    try {
      const result = await bridge.chooseSaveDirectory();
      if (!result?.canceled) {
        renderShareDirectorySetting(result?.directory || "");
        showToast("导出位置已更新");
      }
    } catch (error) {
      showToast(error?.message || "导出位置修改失败");
    } finally {
      el.settingShareDirectoryChange.disabled = false;
    }
  }

  function renderChampionNetwork(status) {
    if (!status) return;
    el.settingProxyMode.value = status.mode || "auto";
    el.settingProxyUrl.value = status.url || "";
    el.settingProxyUrlWrap.hidden = el.settingProxyMode.value !== "manual";
    el.settingProxyState.textContent = status.active || "";
    el.settingProxyState.classList?.remove("is-warning","is-danger");
    el.settingProxyState.hidden = !status.active;
  }

  async function loadChampionNetworkStatus(){try{renderChampionNetwork(await api("/api/champions/network",{},"champion-network-state",5000));}catch{}}

  window.addEventListener("online", () => window.desktopNetwork?.refresh());

  async function setupChampionNetwork() {
    el.settingProxyMode.addEventListener("change", () => {
      el.settingProxyUrlWrap.hidden = el.settingProxyMode.value !== "manual";
      if (el.settingProxyMode.value !== "manual") void saveChampionNetwork();
      else el.settingProxyUrl.focus();
    });
    el.settingProxySave.addEventListener("click", () => void saveChampionNetwork());
    el.settingProxyUrl.addEventListener("keydown", (event) => {
      if (event.key === "Enter") { event.preventDefault(); void saveChampionNetwork(); }
    });
    try {
      renderChampionNetwork(await api("/api/champions/network", {}, "champion-network", 5000));
    } catch (error) {
      el.settingProxyState.textContent = `读取失败：${error.message}`;
      el.settingProxyState.hidden=false; el.settingProxyState.classList?.add("is-danger");
    }
  }

  async function saveChampionNetwork() {
    const mode = el.settingProxyMode.value;
    const url = el.settingProxyUrl.value.trim();
    if (mode === "manual" && !url) {
      el.settingProxyState.textContent = "请填写代理地址";
      el.settingProxyState.hidden=false; el.settingProxyState.classList?.add("is-danger");
      el.settingProxyUrl.focus();
      return;
    }
    el.settingProxySave.disabled = true;
    el.settingProxyState.textContent = "正在应用…";
    el.settingProxyState.hidden=false; el.settingProxyState.classList?.remove("is-danger");
    try {
      const status = await api("/api/champions/network", { method: "POST", body: JSON.stringify({ mode, url }) }, "champion-network-save", 7000);
      renderChampionNetwork(status);
      window.desktopNetwork?.refresh();
      showToast("英雄数据网络设置已保存");
    } catch (error) {
      el.settingProxyState.textContent = `保存失败：${error.message}`;
      el.settingProxyState.hidden=false; el.settingProxyState.classList?.add("is-danger");
    } finally {
      el.settingProxySave.disabled = false;
    }
  }

  function setupBackendLifecycle() {
    const bridge = window.desktopBackend;
    if (!bridge) return; // Browsers cannot prove process death from HTTP errors.
    let disposed = false;
    const receive = snapshot => {
      if (disposed || state.destroyed || state.backendExited || snapshot?.state !== "exited") return;
      state.backendExited = true;
      state.statusRequestToken = Number(state.statusRequestToken || 0) + 1;
      clearTimeout(state.statusTimer);
      clearTimeout(state.liveUpdateTimer);
      clearTimeout(state.eventReconnectTimer);
      state.controllers.get("status")?.abort();
      state.eventSource?.close();
      state.eventSource = null;
      window.deepLegendsStatusRecovery?.(false);
      showFatal("本地数据服务已退出，自动重试无法恢复。请重启软件；收藏与设置不会丢失。", true);
    };
    // Subscribe before reading the snapshot, covering exit during page startup.
    const unsubscribe = bridge.onStateChanged?.(receive);
    Promise.resolve().then(() => bridge.getState?.()).then(receive).catch(() => {});
    const dispose = () => {
      disposed = true;
      unsubscribe?.();
      window.removeEventListener("deep-legends:dispose", dispose);
      window.removeEventListener("beforeunload", dispose);
    };
    window.addEventListener("deep-legends:dispose", dispose, { once: true });
    window.addEventListener("beforeunload", dispose, { once: true });
  }

  // Full-page failure is driven by confirmed shell process exit, not poll counts.
  function showFatal(message, backendExited = false) {
    el.connection.className = "connection is-error";
    el.connection.lastElementChild.textContent = "本地助手无响应";
    el.connection.dataset.tooltip = "本地助手无响应";
    const expired = /会话已过期/.test(String(message || ""));
    el.notice.className = "notice is-fatal";
    el.notice.hidden = false;
    el.notice.innerHTML = `<div class="notice-symbol" aria-hidden="true">!</div><div><strong>${backendExited ? "本地数据服务已退出" : expired ? "需要重新连接本地助手" : "无法连接本地助手"}</strong><p>${escapeHTML(expired ? "本地服务重启后页面授权已失效，重新连接即可继续使用，收藏与设置都不会丢失。" : message)}</p></div><button class="text-button" type="button" data-fatal-reload>${backendExited ? "重启软件" : "重新连接"}</button>`;
    el.notice.querySelector("[data-fatal-reload]")?.addEventListener("click", async () => {
      if (!backendExited) { location.reload(); return; }
      try {
        if (await window.desktopBackend?.restart?.()) return;
      } catch (_) {}
      showToast("自动重启未成功，请关闭软件后重新打开。");
    });
    el.clientLaunchpad.hidden = true;
    updateWorkspaceAvailability({ connected: false });
    document.body.classList.add("is-fatal");
    hideReadingOverlay();
  }

  window.desktopDiagnostics?.onError?.(message => showToast(`诊断日志保存失败：${message}`));
  let toastTimer = 0;
  function showToast(message, duration = 3200) { clearTimeout(toastTimer); el.toast.textContent = message; const owner=el.toast.ownerDocument;if(owner)(owner.querySelector("dialog[open]") || owner.body).appendChild(el.toast); el.toast.hidden = false; toastTimer = setTimeout(() => { el.toast.hidden = true; }, duration); }
  window.deepLegendsToast = showToast;
  function localeCompare(left, right) { return String(left || "").localeCompare(String(right || ""), "zh-CN", { numeric: true, sensitivity: "base" }); }
  const rarityKeys = { "卓越": "transcendent", "圣堂": "exalted", "神话": "mythic", "终极": "ultimate", "传说": "legendary", "限定": "limited", "史诗": "epic", "王者": "royal", "勇士": "brave", "典藏": "archive", "未分级": "unranked" };
  const rarityRanks = { transcendent: 0, exalted: 1, mythic: 2, ultimate: 3, legendary: 4, limited: 5, epic: 6, royal: 7, brave: 8, archive: 9, unranked: 10 };
  const mythicSubRanks = { "神话幻想": 0, "殿堂系列": 1, "总决赛FMVP系列": 2, "战队系列": 3, "至臻": 4, "海克斯系列": 5, "水晶系列": 6, "灰烬系列": 7, "周年系列": 8, "强行神话": 9 };
  const qualityLabels = { transcendent: "卓越", exalted: "圣堂", mythic: "神话", ultimate: "终极", legendary: "传说", limited: "限定", epic: "史诗", royal: "王者", brave: "勇士", archive: "典藏", unranked: "未分级" };
  function rarityGroup(skin = {}) { if (skin.rarityTier && rarityKeys[skin.rarityTier]) return rarityKeys[skin.rarityTier]; const text = String(skin.rarity || skin).toLocaleLowerCase("en-US"); if (text.includes("exalted")) return "exalted"; if (text.includes("transcendent")) return "transcendent"; if (text.includes("mythic")) return "mythic"; if (text.includes("ultimate")) return "ultimate"; if (text.includes("legend")) return "legendary"; if (text.includes("epic")) return "epic"; return "unranked"; }
  function readableRarity(skin) { return skin?.rarityTier || qualityLabels[rarityGroup(skin)] || "未分级"; }
  function compareRarity(left, right) { return (rarityRanks[rarityGroup(left)] ?? 99) - (rarityRanks[rarityGroup(right)] ?? 99) || (mythicSubRanks[left.raritySubtier] ?? 99) - (mythicSubRanks[right.raritySubtier] ?? 99) || localeCompare(left.raritySubtier || "", right.raritySubtier || ""); }
  function poolRarityGroup(skin) {
    const id = Number(skin?.id);
    if (id === 13001 || id === 1010) return "limited";
    return rarityGroup(skin);
  }
  function comparePoolRarity(left, right) {
    const ranks = { limited: 0, legendary: 1, epic: 2, royal: 3, brave: 4, archive: 5, unranked: 6 };
    return (ranks[poolRarityGroup(left)] ?? 99) - (ranks[poolRarityGroup(right)] ?? 99) || (releaseTime(left) - releaseTime(right)) || Number(left.id) - Number(right.id) || localeCompare(left.name, right.name);
  }
  function qualityToken(rarity, subtier = "") { return subtier ? `${rarity}:${subtier}` : rarity; }
  function qualitySelectionMatches(skin) {
    if (!state.qualitySelections.size) return true;
    const rarity = rarityGroup(skin);
    return state.qualitySelections.has(rarity) || (rarity === "mythic" && state.qualitySelections.has(qualityToken(rarity, skin.raritySubtier || "")));
  }
  function qualitySelectionLabel(token) {
    const separator = token.indexOf(":");
    return separator < 0 ? qualityLabels[token] || token : `神话 · ${token.slice(separator + 1)}`;
  }
  function updateQualityMenu() {
    for (const option of el.rarityMenu.querySelectorAll("[data-rarity]")) {
      const rarity = option.dataset.rarity;
      const token = qualityToken(rarity, option.dataset.subtier || "");
      const checked = rarity === "all" ? state.qualitySelections.size === 0 : state.qualitySelections.has(token);
      option.setAttribute("aria-checked", String(checked));
    }
    const selected = [...state.qualitySelections];
    el.rarityButton.textContent = selected.length === 0 ? "全部品质" : selected.length === 1 ? qualitySelectionLabel(selected[0]) : `已选 ${selected.length} 项`;
  }
  function toggleQualitySelection(option) {
    const rarity = option.dataset.rarity;
    const subtier = option.dataset.subtier || "";
    if (rarity === "all") {
      state.qualitySelections.clear();
    } else {
      const token = qualityToken(rarity, subtier);
      if (rarity === "mythic" && !subtier) {
        for (const selected of [...state.qualitySelections]) if (selected.startsWith("mythic:")) state.qualitySelections.delete(selected);
      } else if (rarity === "mythic" && subtier) {
        state.qualitySelections.delete("mythic");
      }
      if (state.qualitySelections.has(token)) state.qualitySelections.delete(token); else state.qualitySelections.add(token);
    }
    updateQualityMenu();
    renderItems();
  }
  function releaseTime(skin) { const value = Date.parse(skin?.releaseDate || ""); return Number.isFinite(value) ? value : 0; }
  function sourceStateLabel(value) { return ({ success: "已验证", available: "可用", warning: "口径差异", conflict: "证据冲突", unsupported: "不支持", failed: "失败", invalid: "无效" })[value] || value; }
  function discoveryResultLabel(value) { return ({ connected: "已连接", searching: "正在探测", "process-not-found": "未发现进程", "credentials-unreadable": "凭据不可读", "probe-failed": "接口未就绪", "process-query-failed": "进程查询失败", unsupported: "系统不支持" })[value] || value || "尚未探测"; }
  function capabilityName(value) { return ({ "summoner-profile": "玩家主页资料", "player-loot": "客户端战利品", "sanctum-sparks": "圣堂花火", "pending-rewards": "待领取奖励", "owned-champions": "已拥有英雄", "owned-chromas": "已拥有炫彩", "skin-acquisition-time": "皮肤获取时间", "champion-mastery": "英雄熟练度" })[value] || value || "未知能力"; }
  function lootToken(item) { return String(item?.lootId || item?.lootName || "").trim().replace(/[\s-]+/g, "_").toUpperCase(); }
	  function lootName(item) {
		const localized = String(item?.localizedName || "").trim();
		return item?.displayName || (localized === "未命名战利品" ? "" : localized) || item?.lootName || item?.lootId || "客户端返回的空白条目";
	  }
  function lootNamePending(item) {
	return Boolean(item?.dataPending);
  }
  function lootTypeLabel(item) {
    const type = String(item?.type || item?.displayCategories || "").toUpperCase();
    if (item?.kind) return item.kind;
    return ({ SKIN_RENTAL: "皮肤碎片", CHAMPION_SKIN: "完整皮肤", SKIN_SHARD: "皮肤碎片", CHAMPION: "英雄碎片", CURRENCY: "精粹", MATERIAL: "材料", CHEST: "宝箱", STATSTONE_SHARD: "永恒星碑碎片" })[type] || item?.category || "战利品";
  }
  function lootImagePaths(item) {
    const token = lootToken(item);
    const fixed = {
      CURRENCY_CHAMPION: "/loot-icons/blue-essence.png",
      CURRENCY_COSMETIC: "/loot-icons/orange-essence.png",
      MATERIAL_KEY: "/loot-icons/hextech-key.png",
      MATERIAL_KEY_FRAGMENT: "/loot-icons/key-fragment.png",
      CHEST_CHAMPION_MASTERY: "/loot-icons/hextech-chest-transparent.png",
	  CHEST_PROMOTION: "/loot-icons/promotion-chest.png",
	  CHEST_GENERIC: "/loot-icons/promotion-chest.png",
      CURRENCY_ANCIENT_SPARK: "/loot-icons/sanctum-spark.svg",
    };
    return [...new Set([fixed[token], item.tilePath, item.asset, item.splashPath].filter(Boolean))];
  }
  // Normalize loot artwork by visible-pixel bounds, using blue essence as the reference.
  const LOOT_ICON_BOX = 70;
  const LOOT_ICON_TARGET = 60;
  const LOOT_ICON_MAX_SIDE = 78;
  function lootIconFit(alpha, size) {
    let minX = size, minY = size, maxX = -1, maxY = -1;
    for (let y = 0; y < size; y++) {
      for (let x = 0; x < size; x++) {
        if (alpha[y * size + x] > 16) {
          if (x < minX) minX = x;
          if (x > maxX) maxX = x;
          if (y < minY) minY = y;
          if (y > maxY) maxY = y;
        }
      }
    }
    if (maxX < 0) return null;
    const width = maxX - minX + 1, height = maxY - minY + 1;
    // 外框铺满整张图说明图片自带不透明底，量不出主体，保持原样。
    if (width >= size - 1 && height >= size - 1) return null;
    const byMean = LOOT_ICON_TARGET / (Math.sqrt(width * height) / size * LOOT_ICON_BOX);
    const byMaxSide = LOOT_ICON_MAX_SIDE / (Math.max(width, height) / size * LOOT_ICON_BOX);
    const scale = Math.min(3, Math.max(0.5, Math.min(byMean, byMaxSide)));
    const dx = -((minX + maxX + 1) / 2 - size / 2) / size * LOOT_ICON_BOX * scale;
    const dy = -((minY + maxY + 1) / 2 - size / 2) / size * LOOT_ICON_BOX * scale;
    return { scale: Number(scale.toFixed(3)), dx: Number(dx.toFixed(2)), dy: Number(dy.toFixed(2)) };
  }
  function normalizeLootIcon(image) {
    try {
      const size = 128;
      const canvas = document.createElement("canvas");
      canvas.width = size; canvas.height = size;
      const context = canvas.getContext("2d", { willReadFrequently: true });
      const width = image.naturalWidth || size, height = image.naturalHeight || size;
      const ratio = Math.min(size / width, size / height);
      context.drawImage(image, (size - width * ratio) / 2, (size - height * ratio) / 2, width * ratio, height * ratio);
      const pixels = context.getImageData(0, 0, size, size).data;
      const alpha = new Uint8Array(size * size);
      for (let index = 0; index < alpha.length; index++) alpha[index] = pixels[index * 4 + 3];
      const fit = lootIconFit(alpha, size);
      if (!fit) return;
      image.style.setProperty("--loot-icon-scale", String(fit.scale));
      image.style.setProperty("--loot-icon-dx", `${fit.dx}px`);
      image.style.setProperty("--loot-icon-dy", `${fit.dy}px`);
    } catch {}
  }
  function loadNextLootImage(image, first = false) {
    if (first) {
      image.dataset.index = "0";
      image.addEventListener("error", () => loadNextLootImage(image));
      image.addEventListener("load", () => { image.closest(".loot-art")?.classList.add("has-image"); normalizeLootIcon(image); });
    }
    const paths = decodeURIComponent(image.dataset.paths || "").split("\n").filter(Boolean);
    const index = Number(image.dataset.index || 0);
    if (index >= paths.length) { image.hidden = true; image.closest(".loot-art")?.classList.remove("has-image"); return; }
    image.hidden = false;
    image.dataset.index = String(index + 1);
    image.setAttribute("data-queued-src", paths[index].startsWith("/loot-icons/") ? paths[index] : `/api/image?path=${encodeURIComponent(paths[index])}`);
  }
  function reconcileAccountRegions(regions) {
    const content = el.accountContent;
    const previous = content._accountRegions;
    const hero = content.querySelector(".account-hero");
    const identity = hero.querySelector(".account-identity");
    const reward = content.querySelector(".account-section:not(.loot-category)");
    const insert = (old, before, html) => {
      old?.remove();
      if (html) before.insertAdjacentHTML("beforebegin", html);
    };
    const syncHTML = (node, key) => {
      if (previous[key] !== regions[key]) node.innerHTML = regions[key];
    };
    if (previous.backgroundArt !== regions.backgroundArt) {
      hero.classList.remove("has-loaded-image");
      const avatar = identity.previousElementSibling;
      insert(hero.querySelector(".summoner-strip-art"), avatar, regions.backgroundArt);
    }
    if (previous.profileIcon !== regions.profileIcon) insert(identity.previousElementSibling, identity, regions.profileIcon);
    if (previous.backgroundArt !== regions.backgroundArt || previous.profileIcon !== regions.profileIcon) {
      window.deepLegendsGameIcons?.prepareImages?.(hero);
    }
    syncHTML(identity.querySelector("h3"), "name");
    syncHTML(identity.lastElementChild, "level");
    const [skins, rewards] = hero.querySelectorAll(".account-facts dd");
    syncHTML(skins, "skins");
    syncHTML(rewards, "rewards");
    syncHTML(reward.querySelector(".section-count"), "rewardGroups");
    if (previous.rewardBody !== regions.rewardBody) {
      reward.querySelector(".reward-grid,.empty-state").outerHTML = regions.rewardBody;
    }
    syncHTML(content.querySelector(".capability-list"), "sources");
    if (previous.notice !== regions.notice) {
      content.querySelector("[data-account-pending]")?.remove();
      if (regions.notice) hero.insertAdjacentHTML("afterend", regions.notice);
    }
    if (previous.empty !== regions.empty) insert(content.querySelector("[data-account-empty]"), reward, regions.empty);
    content._accountRegions = regions;
  }

  function reconcileAccountLoot(groups, sectionHTML, isCurrent, complete) {
    const content = el.accountContent;
    const reward = content.querySelector(".account-section:not(.loot-category)");
    const tasks = [];
    // Walk backwards so a category added later goes in front of its successor.
    let next = content.querySelector("[data-account-empty]") || reward;
    for (const [category, group] of [...groups].reverse()) {
      const slug = lootCategorySlug(category);
      let section = content.querySelector(".loot-category.category-" + slug);
      if (!group.size) { section?.remove(); continue; }
      if (!section) {
        next.insertAdjacentHTML("beforebegin", sectionHTML(category));
        section = next.previousElementSibling;
      }
      next = section;
      const grid = section.querySelector(".loot-card-grid");
      const mounted = new Map([...grid.children].map(card => [card.dataset.lootCollectionId, card]));
      for (const [id, card] of mounted) if (!group.has(id)) card.remove();
      let position = 0;
      for (const [id, item] of group) {
        const index = position++;
        tasks.push(() => {
          let card = mounted.get(id);
          const markup = lootCard(item);
          if (card?._lootMarkup !== markup) {
            const template = document.createElement("template");
            template.innerHTML = markup;
            const fresh = template.content.firstElementChild;
            fresh._lootMarkup = markup;
            card?.replaceWith(fresh);
            card = fresh;
            for (const image of card.querySelectorAll(".loot-art img")) loadNextLootImage(image, true);
          }
          const sibling = grid.children[index];
          if (sibling !== card) grid.insertBefore(card, sibling || null);
          window.deepLegendsCollectionNewItems?.decorate(card, "loot-" + slug, id);
        });
      }
    }
    let index = 0;
    const run = () => {
      if (!isCurrent()) return;
      const first = index === 0;
      const started = performance.now();
      let rendered = 0;
      while (index < tasks.length && (first ? rendered < 40 : rendered === 0 || performance.now() - started < 7)) {
        tasks[index++]();
        rendered++;
      }
      if (index < tasks.length) requestAnimationFrame(run);
      else complete();
    };
    run();
  }
  function reconcileChromaCatalog(items,generation) {
    const sections=new Map([...el.grid.querySelectorAll('.chroma-section')].map(section=>[section.dataset.collectionGroup,section]));
    const groups=new Map();
    for(const item of items){const key=String(item.championId || item.championName || 'unknown');if(!groups.has(key))groups.set(key,[]);groups.get(key).push(item);}
    const tasks=[],wanted=new Set(['prestige',...groups.keys()]);
    for(const [key,section] of sections)if(!wanted.has(key)){cancelDeferredImages(section);section.remove();}
    const prestige=items.filter(item=>item.isPrestige);let prestigeSection=sections.get('prestige');
    el.grid.querySelector('.chroma-prestige-status')?.remove();
    if(prestige.length){
      if(!prestigeSection){prestigeSection=document.createElement('section');prestigeSection.className='chroma-section prestige-section';prestigeSection.dataset.collectionGroup='prestige';prestigeSection.innerHTML='<header class="champion-heading"><div><h2>臻彩</h2><span></span></div></header><div class="chroma-prestige-grid"></div>';el.grid.prepend(prestigeSection);}
      prestigeSection.querySelector('header span').textContent=`${formatNumber(prestige.length)} 款 · 独立原画`;prestigeSection.classList.toggle('has-owned',prestige.some(item=>item.owned));
      const grid=prestigeSection.querySelector('.chroma-prestige-grid');const mounted=new Map([...grid.children].map(card=>[card.dataset.collectionId,card]));const ids=new Set(prestige.map(item=>String(item.id)));
      for(const [id,card] of mounted)if(!ids.has(id)){cancelDeferredImages(card);card.remove();}
      prestige.forEach((item,index)=>tasks.push(()=>{let card=mounted.get(String(item.id));if(!card){card=makeChromaCard(item,prestige);mounted.set(String(item.id),card);}else{card._collectionSkin=item;card._collectionCandidates=prestige;card.classList.toggle('is-locked',!item.owned);window.deepLegendsCollectionNewItems?.decorate(card,'chromas',item.id);}if(grid.children[index]!==card)grid.insertBefore(card,grid.children[index] || null);return 1;}));
    }else prestigeSection?.remove();
    for(const [key,group] of groups){
      let section=sections.get(key);if(!section){section=document.createElement('section');section.className='chroma-section champion-group';section.dataset.collectionGroup=key;section.innerHTML='<header class="champion-heading"><div><h2></h2><span class="chroma-section-summary"></span></div><span class="mastery-summary"></span></header><div class="chroma-stack-grid"></div>';el.grid.append(section);}
      applyChromaGroupClasses(section,group);section.querySelector('h2').textContent=group[0].championName || `英雄 ID ${key}`;
      updateChromaSummary(section.querySelector('.chroma-section-summary'),group,'款炫彩');section.querySelector('.mastery-summary').textContent=group[0].championMasteryPoints?`熟练度 ${formatNumber(group[0].championMasteryPoints)}`:'尚无熟练度记录';
      const parents=new Map();for(const item of group){const id=String(item.parentSkinId || item.id);if(!parents.has(id))parents.set(id,{name:item.parentSkinName || item.name,items:[]});parents.get(id).items.push(item);}
      const grid=section.querySelector('.chroma-stack-grid'),stacks=new Map([...grid.children].map(stack=>[stack.dataset.collectionParent,stack]));
      for(const [id,stack] of stacks)if(!parents.has(id)){cancelDeferredImages(stack);stack.remove();}
      for(const [id,parent] of parents){
        let stack=stacks.get(id);if(!stack){stack=makeChromaStack({...parent,items:[]});stack.dataset.collectionParent=id;grid.append(stack);}
        applyChromaGroupClasses(stack,parent.items);updateChromaSummary(stack.querySelector('.chroma-stack-summary'),parent.items);stack.querySelector('header strong').textContent=parent.name;
        const cards=stack.querySelector('.chroma-stack-cards'),mounted=new Map([...cards.children].map(card=>[card.dataset.collectionId,card])),ids=new Set(parent.items.map(item=>String(item.id)));
        for(const [cardID,card] of mounted)if(!ids.has(cardID)){cancelDeferredImages(card);card.remove();}
        parent.items.forEach((item,index)=>tasks.push(()=>{let card=mounted.get(String(item.id));if(!card){card=makeChromaMiniCard(item,parent.items);mounted.set(String(item.id),card);}card._collectionSkin=item;card._collectionCandidates=parent.items;card.classList.toggle('is-owned',Boolean(item.owned));card.classList.toggle('is-locked',!item.owned);card.setAttribute('aria-label',`${item.owned?'已拥有':'未获取'}，查看 ${item.name}`);card.querySelector('.chroma-mini-lock')?.remove();if(!item.owned)card.querySelector('.chroma-mini-art').insertAdjacentHTML('beforeend','<span class="chroma-mini-lock" aria-hidden="true">🔒</span>');window.deepLegendsCollectionNewItems?.decorate(card,'chromas',item.id);if(cards.children[index]!==card)cards.insertBefore(card,cards.children[index] || null);cards.dispatchEvent(new Event('scroll'));return 1;}));
      }
    }
    runRenderTasks(tasks,generation,'renderGeneration',40);
  }
  function updateChromaSummary(node,items,noun='款') { const scratch=document.createElement('span');scratch.innerHTML=`<span ${chromaSummaryAttributes(items,noun)}></span>`;for(const [key,value] of Object.entries(scratch.firstChild.dataset))node.dataset[key]=value; }
  function lootCard(item) {
    const category = item.category || "材料";
    const slug = lootCategorySlug(category);
    const tokenClass = lootToken(item).toLocaleLowerCase("en-US").replace(/[^a-z0-9]+/g, "-");
    const paths = lootImagePaths(item);
    const art = paths.length ? `<img data-paths="${encodeURIComponent(paths.join("\n"))}" alt="" loading="lazy" decoding="async">` : "";
	const ownership = category === "皮肤" && item.skinOwnedKnown
	  ? `<small class="loot-ownership ${item.skinOwned ? "is-owned" : "is-unowned"}">${item.skinOwned ? "已拥有" : "可升级"}</small>`
      : ["表情", "守卫", "图标"].includes(category) && item.ownedKnown
        ? `<small class="loot-ownership ${item.owned ? "is-owned" : "is-missing"}">${item.owned ? "已拥有" : "未拥有"}</small>`
        : "";
	const essenceIcon = '<img src="/loot-icons/orange-essence.png" alt="橙色精粹">';
	const canUpgrade = !item.skinOwnedKnown || !item.skinOwned;
	const namePending = lootNamePending(item);
	const essence = category === "皮肤" && (Number(item.disenchantValue) > 0 || (canUpgrade && Number(item.upgradeEssenceValue) > 0))
	  ? `<div class="loot-essence-values">${Number(item.disenchantValue) > 0 ? `<span>分解 <b>+ ${formatNumber(item.disenchantValue)}</b>${essenceIcon}</span>` : ""}${canUpgrade && Number(item.upgradeEssenceValue) > 0 ? `<span>升级 <b>− ${formatNumber(item.upgradeEssenceValue)}</b>${essenceIcon}</span>` : ""}</div>`
	  : "";
    return `<article data-loot-collection-id="${escapeHTML(item.lootId || '')}" data-loot-collection-kind="${slug}" class="loot-card category-${slug}${tokenClass ? ` loot-${tokenClass}` : ""}${namePending ? " is-name-pending" : ""}"><span class="loot-art" aria-hidden="true"><span>${lootCategoryIcon(category)}</span>${art}</span><div class="loot-card-copy"><span>${escapeHTML(lootTypeLabel(item))}</span><strong>${escapeHTML(lootName(item))}</strong>${namePending ? '<small class="loot-name-pending">客户端数据暂未同步，可稍后重试</small>' : ""}${ownership}${essence}</div><div class="loot-card-end"><b>× ${formatNumber(item.count)}</b></div></article>`;
  }
  function lootCategorySlug(category) { return ({ "材料": "material", "宝箱": "chest", "英雄": "champion", "皮肤": "skin", "小小英雄": "companion", "永恒星碑": "eternal", "表情": "emote", "守卫": "ward", "图标": "icon" })[category] || "material"; }
  function lootCategoryIcon(category) {
    const paths = {
      "宝箱": '<path d="M4 4h16l2 6v10H2V10l2-6Zm2 2-1 4h14l-1-4H6Zm-2 6v6h16v-6h-6v3h-4v-3H4Z"/>',
      "材料": '<path d="M6 3h12l3 5-3 13H6L3 8l3-5Zm2 3L6 9l2 9h8l2-9-2-3H8Zm1 4h6v2H9v-2Z"/>',
      "英雄": '<path d="m12 2 7 4v6c0 4.7-3 8-7 10-4-2-7-5.3-7-10V6l7-4Zm0 3L8 7.3v4.5c0 3 1.6 5.3 4 6.9 2.4-1.6 4-3.9 4-6.9V7.3L12 5Zm-3 4h6l-1 6h-4L9 9Z"/>',
      "皮肤": '<path d="M4 5.5 8.5 3 12 5l3.5-2L20 5.5V13c0 4.4-3.7 7.3-8 9-4.3-1.7-8-4.6-8-9V5.5Zm3 2V13c0 2.6 2 4.5 5 5.9 3-1.4 5-3.3 5-5.9V7.5l-1.5-.8L12 9 8.5 6.7 7 7.5Zm1.5 3.5 2 1 1.5-1.5 1.5 1.5 2-1v3.5l-3.5 2-3.5-2V11Z"/>',
      "小小英雄": '<path d="M12 2c4.4 0 8 3.1 8 7 0 2.3-1.2 4.2-3.1 5.5L18 20l-4-2-2 4-2-4-4 2 1.1-5.5A6.7 6.7 0 0 1 4 9c0-3.9 3.6-7 8-7Zm-3 6a1.4 1.4 0 1 0 0 2.8A1.4 1.4 0 0 0 9 8Zm6 0a1.4 1.4 0 1 0 0 2.8A1.4 1.4 0 0 0 15 8Zm-6 5c.8 1.2 1.8 1.8 3 1.8s2.2-.6 3-1.8H9Z"/>',
      "永恒星碑": '<path d="M13 2c.3 3-1.4 4.6-2.9 6.1C8.5 9.7 7 11.2 7 14a5 5 0 0 0 10 0c0-2.1-.9-4.2-2.7-6.4.2 2.6-.6 4.1-2.3 5.4.4-3.6-1.2-6.1 1-11Zm-1 18a3 3 0 0 1-3-3c0-1.3.7-2.4 1.7-3.5.2 1.7.8 2.8 1.8 3.5.6-1 .9-2 .7-3.4 1.1 1.2 1.8 2.3 1.8 3.4a3 3 0 0 1-3 3Z"/>',
      "表情": '<path d="M12 2a10 10 0 1 1 0 20 10 10 0 0 1 0-20ZM8.5 8A1.5 1.5 0 1 0 8.5 11a1.5 1.5 0 0 0 0-3Zm7 0a1.5 1.5 0 1 0 0 3 1.5 1.5 0 0 0 0-3Zm-8 6c.9 2 2.4 3 4.5 3s3.6-1 4.5-3h-9Z"/>',
      "守卫": '<path d="M12 2 7 7v5l-3 4 5 1 3 5 3-5 5-1-3-4V7l-5-5Zm0 4 2 2v5l1 1.5-2 .5-1 2-1-2-2-.5 1-1.5V8l2-2Z"/>',
      "图标": '<path d="M12 2a7 7 0 0 1 4.7 12.2A9.5 9.5 0 0 1 21 22H3a9.5 9.5 0 0 1 4.3-7.8A7 7 0 0 1 12 2Zm0 3a4 4 0 1 0 0 8 4 4 0 0 0 0-8Zm0 11c-2.4 0-4.5 1.1-5.8 3h11.6A7 7 0 0 0 12 16Z"/>',
    };
    return `<svg viewBox="0 0 24 24" focusable="false">${paths[category] || paths["材料"]}</svg>`;
  }
  function playerName(summoner) { return window.deepLegendsPrivacy?.name(summoner,{context:"identity"}) || summoner.gameName || summoner.displayName || "当前召唤师"; }
  function rewardStatusLabel(value) { return ({ PENDING_SELECTION: "待选择", PENDING: "待领取", CREATED: "待处理" })[String(value || "").toUpperCase()] || value || "待处理"; }
  const integerFormatter = new Intl.NumberFormat("zh-CN");
  function formatNumber(value) { const number = Number(value); return Number.isFinite(number) ? integerFormatter.format(number) : "—"; }
  function formatFileSize(value) { const bytes = Math.max(0, Number(value) || 0); if (bytes < 1024) return `${formatNumber(bytes)} B`; if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(bytes < 10 * 1024 ? 1 : 0)} KiB`; return `${(bytes / (1024 * 1024)).toFixed(2)} MiB`; }
  function formatDateTime(value) { const date = new Date(value); return Number.isNaN(date.valueOf()) ? "时间未知" : new Intl.DateTimeFormat("zh-CN", { year: "numeric", month: "2-digit", day: "2-digit", hour: "2-digit", minute: "2-digit", second: "2-digit" }).format(date); }
  // Timestamped diagnostic names prevent file collisions.
  function diagnosticExportFilename() {
    const date = new Date();
    const pad = (value) => String(value).padStart(2, "0");
    const stamp = `${pad(date.getMonth() + 1)}${pad(date.getDate())}-${pad(date.getHours())}${pad(date.getMinutes())}`;
    return `lol-loot-diagnostics-${stamp}.jsonl`;
  }
  function shortHash(value = "") { return value ? `${value.slice(0, 12)}…` : "—"; }
  function safeHTTPURL(value) { try { const parsed = new URL(value); return parsed.protocol === "https:" || parsed.protocol === "http:"; } catch (_) { return false; } }

  function softResetShellState() {
    for (const controller of state.controllers.values()) controller.abort();
    state.controllers.clear();
    updateReadingOverlay();
    // Manual reads preserve the live channel; genuine reconnects still resync.
    clearTimeout(state.statusTimer);
    clearTimeout(state.liveUpdateTimer);
    state.liveUpdateSlices.clear();
    state.statusDelay = STATUS_INTERVAL;
    state.skinsCache?.clear();
    void refreshStatus(false);
  }

  async function runManualRefresh() {
    if (state.manualRefreshing) return;
    const token=state.manualRefreshToken=(state.manualRefreshToken||0)+1,started=performance.now(),stop=Symbol("released");
    const metrics={started:Date.now(),overview_requests:0,canceled_requests:0,label_changes:0};
    let wake,stage="api";
    const released=new Promise(resolve=>wake=()=>resolve(stop));
    const current=()=>state.manualRefreshToken===token;
    const release=(reason,at=stage)=>{
      if(!current())return;
      state.manualRefreshToken++;state.manualRefreshing=false;state.manualRefreshRelease=null;
      state.manualRefreshTimedOut=reason!=="complete";
      wake();
      el.refresh.disabled=false;setRefreshBusy(false);if(state.status)renderStatus();
      window.reportFlowDiagnostic?.("manual_refresh_client",reason,{overview_requests:metrics.overview_requests,canceled_requests:metrics.canceled_requests,busy_ms:Math.max(1,Math.round(performance.now()-started)),label_changes:metrics.label_changes,...(at?{stage:at}:{})});
      if(state.manualRefreshMetrics===metrics)state.manualRefreshMetrics=null;
    };
    const bounded=async(work,limit,at)=>{
      stage=at;let timer;
      try{const value=await Promise.race([work,released,new Promise(resolve=>timer=setTimeout(()=>resolve(stop),Math.max(0,Math.min(limit,90000-(performance.now()-started)))))]);if(value===stop&&current())release("timeout",at);return value;}
      finally{clearTimeout(timer);}
    };
    state.manualRefreshMetrics=metrics;state.manualRefreshTimedOut=false;state.manualRefreshing=true;
    state.manualRefreshDeadline=Date.now()+90000;state.manualRefreshRelease=release;
    el.refresh.disabled=true;
    try{
      setRefreshBusy(true);showToast("正在重新读取对局与总览");softResetShellState();if(!current())return;
      let refreshError=null;
      try{if(await bounded(api("/api/refresh?source=user_refresh",{method:"POST"},"refresh-background"),20000,"api")===stop||!current())return;if(state.status)state.status.syncing=true;}
      catch(error){if(error.name!=="RequestCancelled")refreshError=error;}
      if(!current())return;
      const waitFor=[];window.dispatchEvent(new CustomEvent("deep-legends:hard-refresh",{detail:{waitFor,reason:"manual"}}));
      if(await bounded(Promise.allSettled(waitFor),20000,"hard-refresh-wait")===stop||!current())return;
      if(!refreshError){
        const poll=async()=>{await refreshStatus(false);while(current()&&state.status?.connected&&state.status.syncing&&!state.destroyed&&!state.backendExited){await new Promise(resolve=>setTimeout(resolve,200));if(current())await refreshStatus(false);}};
        if(await bounded(poll(),60000,"status-poll")===stop||!current())return;
      }
      if(refreshError)showToast(`收藏后台补刷未启动：${refreshError.message}`);else showToast("对局与总览已重新读取");
    }finally{if(current())release("complete","");}
  }
  el.refresh.addEventListener("click",runManualRefresh);
  window.addEventListener('deep-legends:manual-refresh-metric',event=>{
    const metric=state.manualRefreshMetrics;if(!metric)return;
    metric.overview_requests+=Number(event.detail?.overview_requests || 0);
    metric.canceled_requests+=Number(event.detail?.canceled_requests || 0);
  });
  el.startupLoadingRetry?.addEventListener("click", retrySummonerIdentity);
  el.quit.addEventListener("click", async () => { if (!confirm("退出 Deep Legends？")) return; state.destroyed = true; window.dispatchEvent(new CustomEvent("deep-legends:dispose")); clearTimeout(state.statusTimer); clearTimeout(state.liveUpdateTimer); clearTimeout(state.eventReconnectTimer); state.eventSource?.close(); for (const controller of state.controllers.values()) controller.abort(); state.controllers.clear(); try { await fetch("/api/quit", { method: "POST" }); } catch (_) {} document.body.innerHTML = '<main class="shell"><section class="empty-state"><strong>Deep Legends 已退出</strong><p>现在可以关闭这个页面。</p></section></main>'; });
  el.settingTheme.addEventListener("change", () => { savePreference("theme", el.settingTheme.value); applyAppearance(); });
  el.settingUiScale.addEventListener("change", () => {
    uiScaleRevision += 1;
    uiScaleReady = true;
    savePreference("ui-scale", el.settingUiScale.value);
    renderUiScaleSetting();
  });
  el.densityToggle.addEventListener("click", toggleDensity);
  el.settingShareDirectoryChange.addEventListener("click", changeShareDirectory);

  /* ---------- 顶部召唤师搜索：名称 + # 编号，支持整段粘贴自动拆分 ---------- */
  function splitRiotID(raw) {
    const value = String(raw || "").trim();
    const hashIndex = value.indexOf("#");
    if (hashIndex < 0) return null;
    return { name: value.slice(0, hashIndex).trim(), tag: value.slice(hashIndex + 1).replace(/#/g, "").trim() };
  }

  function absorbPastedRiotID(input) {
    const parts = splitRiotID(input.value);
    if (!parts) return false;
    el.playerSearchName.value = parts.name;
    if (parts.tag || input === el.playerSearchTag) el.playerSearchTag.value = parts.tag;
    el.playerSearchTag.focus();
    // 粘贴完整 Riot ID 后保留编号输入框的焦点，但不要选中内容；
    // 选中态会让用户继续输入时意外覆盖刚粘贴的编号。
    const caret = el.playerSearchTag.value.length;
    el.playerSearchTag.setSelectionRange?.(caret, caret);
    return true;
  }

  const RIOT_REGION_LABELS = {kr:"韩服",jp1:"日服",na1:"美服",euw1:"欧西",eun1:"欧北东",tw2:"台服",sg2:"东南亚",br1:"巴西",la1:"拉北",la2:"拉南",me1:"中东",oc1:"大洋洲",ru:"俄服",tr1:"土耳其",vn2:"越南"};
  function isRiotSearchRegion(region) { return Object.hasOwn(RIOT_REGION_LABELS, String(region || "").toLowerCase()); }
  let searchClientPlatform = "", searchClientReady=false, searchClientServer="",searchClientIdentity="";
  function searchRegion() { const region = el.playerSearchRegion.dataset.region; return region === "riot-follow" ? (state.status?.connected && isRiotSearchRegion(state.status?.clientRegion) ? state.status.clientRegion : "") : isRiotSearchRegion(region) ? region : ""; }
  function searchServerID() { return searchRegion() ? "" : (el.playerSearchRegion.dataset.serverId || ""); }

  function submitPlayerSearch() {
    absorbPastedRiotID(el.playerSearchName);
    const region = searchRegion();
    const serverId = searchServerID();
    if (el.playerSearchRegion.dataset.region === "riot-follow" && !region) { showToast("“跟随客户端”需要外服客户端正在运行"); return; }
    const gameName = el.playerSearchName.value.trim();
    const tagLine = el.playerSearchTag.value.replace(/#/g, "").trim();
    if (!gameName) { showToast("请填写玩家名称"); el.playerSearchName.focus(); return; }
    // 韩服允许只填名称：后端会用 OP.GG 自动补全出当前编号再查询。
    if (!tagLine && !region) { showToast("请填写 # 后的编号，例如 12345"); el.playerSearchTag.focus(); return; }
    if (!region && state.status?.connected && state.status?.clientRegion !== "TENCENT") { showToast("当前客户端服务器未提供国服查询"); return; }
    if (!region && !serverId && !state.status?.connected) {
      showToast("“跟随客户端”需要英雄联盟客户端正在运行");
      el.playerSearchRegion.focus();
      return;
    }
    if (!region && !state.status?.connected) {
      showToast("国服查询需要本机英雄联盟客户端在运行");
      return;
    }
    if (!region && !serverId && !state.status?.serverId) {
      showToast("无法识别当前客户端服务器，请手动选择国服服务器");
      el.playerSearchRegion.focus();
      return;
    }
    window.dispatchEvent(new CustomEvent("deep-legends:open-player", { detail: { gameName, tagLine, region, serverId, source: "search" } }));
    // Clear only the submitted query, synchronously; a later response must not erase new input.
    el.playerSearchName.value = "";
    el.playerSearchTag.value = "";
    updateSearchClear();
  }

  /* 自定义服务器下拉：一级选择区域，二级选择国服服务器。 */
  function setCNRegionExpanded(expanded) {
    el.playerSearchCnToggle.setAttribute("aria-expanded", String(expanded));
    el.playerSearchCnOptions.hidden = !expanded;
    if (expanded) { el.playerSearchRiotToggle.setAttribute("aria-expanded", "false"); el.playerSearchRiotOptions.hidden = true; }
  }
  function setRiotRegionExpanded(expanded) {
    el.playerSearchRiotToggle.setAttribute("aria-expanded", String(expanded));
    el.playerSearchRiotOptions.hidden = !expanded;
    if (expanded) { setCNRegionExpanded(false); if (el.playerSearchRegion.dataset.region === "cn") applySearchRegion("kr"); }
  }

  function updateSearchRegionLabel(data = state.status) {
    const name = (() => {
    if (el.playerSearchRegion.dataset.region === "riot-follow") {
      const region = data?.connected ? data.clientRegion : "";
      return isRiotSearchRegion(region) ? RIOT_REGION_LABELS[region] : "外服";
    }
    if (isRiotSearchRegion(el.playerSearchRegion.dataset.region)) {
      return RIOT_REGION_LABELS[el.playerSearchRegion.dataset.region];
    }
    const serverId = el.playerSearchRegion.dataset.serverId || "";
    if (serverId) {
      const selected = [...el.playerSearchRegionMenu.querySelectorAll('[data-region-option="cn"]')]
        .find((option) => option.dataset.serverId === serverId);
      return selected?.querySelector("b")?.textContent?.trim() || "国服";
    }
    const clientOption = [...el.playerSearchRegionMenu.querySelectorAll('[data-region-option="cn"]')].find(option=>data?.serverId && option.dataset.serverId===String(data.serverId).toUpperCase());
    const currentServerName = data?.connected ? (clientOption?.querySelector('b')?.textContent?.trim() || String(data.serverName || "").trim()) : "";
    return currentServerName || "国服";
    })();
    el.playerSearchRegionLabel.textContent = name;
    el.playerSearchRegion.ownerDocument.querySelector("#player-search-region-short").textContent = Array.from(name).slice(0, 2).join("");
    el.playerSearchRegion.title = name;
    el.playerSearchRegion.setAttribute("aria-label", name);
    el.playerSearchRegion.closest(".topbar")?.dispatchEvent(new el.playerSearchRegion.ownerDocument.defaultView.Event("topbar-layout"));
  }

  function updateSearchRegionStatus(data) {
    const platform = isRiotSearchRegion(data?.clientRegion) ? data.clientRegion : data?.clientRegion === "TENCENT" ? "cn" : "";
    const ready=data?.clientView?data.clientView.state==='ready':Boolean(data?.connected),server=String(data?.serverId || ''),identity=String(data?.summoner?.playerRef || '');
    const follow=ready && platform && (!searchClientReady || platform!==searchClientPlatform || server!==searchClientServer || identity && identity!==searchClientIdentity);
    if(follow){const from=searchRegion() || el.playerSearchRegion.dataset.serverId || searchClientServer;const trigger=!searchClientReady?'login':platform!==searchClientPlatform || server!==searchClientServer?'platform-change':'identity-change';if(typeof window!=='undefined')window.reportFlowDiagnostic?.('client_follow_client',trigger,{from_group:state.overviewGroup || 'players',to_group:platform==='cn'?'players':'kr',search_from:from,search_to:platform==='cn'?server:platform,applied:true});delete el.playerSearchRegion.dataset.manual;applySearchRegion(platform==='cn'?'cn':'riot-follow','',false);}
    searchClientReady=ready;searchClientPlatform=ready?platform:'';searchClientServer=server;searchClientIdentity=identity;
    const riotAvailable = Boolean(data?.connected && isRiotSearchRegion(data?.clientRegion));
    el.playerSearchRiotFollowClient.disabled = !riotAvailable;
    el.playerSearchRiotFollowClient.setAttribute("aria-disabled", String(!riotAvailable));
    el.playerSearchRiotFollowStatus.textContent = riotAvailable ? `（${RIOT_REGION_LABELS[data.clientRegion]}）` : "需要外服客户端在运行";
    const serverId = data?.connected ? String(data.serverId || "").trim().toUpperCase() : "";
    const serverOption = [...el.playerSearchRegionMenu.querySelectorAll('[data-region-option="cn"]')].find(option=>serverId && option.dataset.serverId===serverId);
    const serverName = data?.connected ? (serverOption?.querySelector('b')?.textContent?.trim() || String(data.serverName || "").trim()) : "";
    const available = Boolean(serverId && serverName);
    el.playerSearchFollowClient.disabled = !available;
    el.playerSearchFollowClient.setAttribute("aria-disabled", String(!available));
    el.playerSearchFollowStatus.textContent = available ? `（${serverName}）` : data?.connected ? "未识别当前服务器" : "需要客户端在运行";
    updateSearchRegionLabel(data);
  }

  function applySearchRegion(value, requestedServerID = "", manual = true) {
    const region = value === "riot-follow" ? value : isRiotSearchRegion(value) ? String(value).toLowerCase() : value === "cn" ? "cn" : "kr";
    const serverId = region !== "cn" ? "" : String(requestedServerID ?? "").trim().toUpperCase();
    const selected = [...el.playerSearchRegionMenu.querySelectorAll("[data-region-option]")].find((option) => (
      option.dataset.regionOption === region && (region !== "cn" || option.dataset.serverId === serverId)
    )) || el.playerSearchRegionMenu.querySelector('[data-region-option="cn"][data-server-id=""]');
    el.playerSearchRegion.dataset.region = region;
    el.playerSearchRegion.dataset.serverId = region !== "cn" ? "" : (selected?.dataset.serverId ?? "");
    for (const option of el.playerSearchRegionMenu.querySelectorAll("[data-region-option]")) {
      option.setAttribute("aria-checked", String(option === selected));
    }
    if (region !== "cn") setCNRegionExpanded(false);
    updateSearchRegionLabel();
    if (manual) {
      el.playerSearchRegion.dataset.manual = "true";
      savePreference("search-region", region);
      savePreference("search-region-manual", "true");
      if (region === "cn") savePreference("search-server-id", el.playerSearchRegion.dataset.serverId);
    }
  }

  function visibleRegionMenuEntries() {
    return [...el.playerSearchRegionMenu.querySelectorAll("[data-region-menu-entry]")]
      .filter((entry) => !entry.disabled && !entry.closest("[hidden]"));
  }

  function closeRegionMenu() { el.playerSearchRegionMenu.hidden = true; el.playerSearchRegion.setAttribute("aria-expanded", "false"); }
  function prefetchLadder() {
    void window.deepLegendsSections?.load?.("ladder")?.then(() => {
      window.dispatchEvent(new CustomEvent("deep-legends:ladder-prefetch"));
    }).catch(() => {});
  }
  document.getElementById("player-search-ladder")?.addEventListener("pointerenter", prefetchLadder);
  el.playerSearchRegion.addEventListener("click", () => {
    const opening = el.playerSearchRegionMenu.hidden;
    if (opening) { setCNRegionExpanded(false); setRiotRegionExpanded(false); prefetchLadder(); }
    el.playerSearchRegionMenu.hidden = !opening;
    el.playerSearchRegion.setAttribute("aria-expanded", String(opening));
    if (opening) {
      const selected = visibleRegionMenuEntries().find((entry) => entry.getAttribute("aria-checked") === "true");
      (selected || (el.playerSearchRegion.dataset.region === "cn" ? el.playerSearchCnToggle : visibleRegionMenuEntries()[0]))?.focus();
    }
  });
  el.playerSearchCnToggle.addEventListener("click", () => setCNRegionExpanded(el.playerSearchCnToggle.getAttribute("aria-expanded") !== "true"));
  el.playerSearchRiotToggle.addEventListener("click", () => setRiotRegionExpanded(el.playerSearchRiotToggle.getAttribute("aria-expanded") !== "true"));
  el.playerSearchRegionMenu.addEventListener("click", (event) => {
    if (event.target.closest("#player-search-ladder")) {
      closeRegionMenu();
      activateSection("ladder");
      document.getElementById("ladder-title")?.focus({ preventScroll: true });
      return;
    }
    if (event.target.closest("#player-search-pro")) {
      closeRegionMenu();
      activateSection("pro-players");
      document.getElementById("pro-players-title")?.focus();
      return;
    }
    const option = event.target.closest("[data-region-option]");
    if (!option || option.disabled) return;
    applySearchRegion(option.dataset.regionOption, option.dataset.serverId ?? "");
    closeRegionMenu();
    el.playerSearchRegion.focus();
  });
  el.playerSearchRegionMenu.addEventListener("keydown", (event) => {
    if (event.key === "Escape") { closeRegionMenu(); el.playerSearchRegion.focus(); return; }
    if (!['ArrowDown', 'ArrowUp', 'Home', 'End'].includes(event.key)) return;
    event.preventDefault();
    const options = visibleRegionMenuEntries();
    if (!options.length) return;
    const current = options.indexOf(document.activeElement);
    const direction = event.key === "ArrowDown" ? 1 : -1;
    const origin = current >= 0 ? current : direction > 0 ? -1 : 0;
    const next = event.key === "Home" ? 0 : event.key === "End" ? options.length - 1 : (origin + direction + options.length) % options.length;
    options[next]?.focus();
  });
  document.addEventListener("click", (event) => { if (!event.target.closest(".player-search-region")) closeRegionMenu(); });
  el.playerSearchCnInfo.dataset.tooltip = CN_SERVER_MERGE_NOTE;

  applySearchRegion(preference("search-region", "kr"), preference("search-server-id", ""), false);
  updateSearchRegionStatus(state.status || {});
  window.addEventListener("deep-legends:status", (event) => updateSearchRegionStatus(event.detail || {}));

  function initAnnouncements() {
    const button = document.getElementById('announcements-button');
    if (!button) return;
    let data = null, phase = 'unknown', visible = !window.desktopWindow, loading = false, stopped = false, manual = false;
    const active = new Set(['ChampSelect','GameStart','InProgress','Reconnect']);
    const busy = () => document.querySelector('dialog[open],[aria-modal="true"]:not(dialog):not([hidden]),[role="dialog"]:not(dialog):not([hidden])') || document.activeElement?.matches('input,textarea,select,[contenteditable="true"]') || document.documentElement.dataset.license === 'enabled' && !document.getElementById('license-overlay')?.hidden;
    async function pump() {
      if (stopped || loading || !data) return;
      let read = [];
      try { read = JSON.parse((globalThis.deepLegendsPreferenceStorage || localStorage).getItem('deep-legends-announcements-read-v1') || '[]'); } catch (_) {}
      if (!Array.isArray(read)) read = [];
      let dismissed=[];try{dismissed=JSON.parse((globalThis.deepLegendsPreferenceStorage || localStorage).getItem('deep-legends-announcements-dismissed-v1') || '[]')}catch(_){}
      const unread = (data.announcements || []).filter(n => (!n.expiresAt || Date.parse(n.expiresAt)>Date.now()) && !read.includes(n.id+':'+n.revision));
      button.classList.toggle('has-announcement-unread', Boolean(unread.length));
      button.dataset.tooltip = unread.length ? '公告：'+unread[0].summary : '公告';
      if (!manual && (phase === 'unknown' || active.has(phase) || !unread.some(n => n.popup && !dismissed.includes(n.id+':'+n.revision)))) return;
      if (!visible || document.hidden || busy()) return;
      loading = true;
      try {
        await window.deepLegendsSections.load('announcements');
        if (stopped) return;
        const mounted = window.deepLegendsAnnouncements.mount(window, {...data, phase, visible});
        stop();
        if (manual) mounted.open();
      } catch (_) { loading = false; }
    }
    const click = () => { manual = true; if (data) void pump(); else void load(); };
    const flow = event => { phase = event.detail?.phase || 'None'; void pump(); };
    const focus = () => queueMicrotask(pump);
    button.addEventListener('click', click);
    window.addEventListener('deep-legends:gameflow', flow);
    window.addEventListener('deep-legends:modal-idle', pump);
    document.addEventListener('focusout', focus);
    document.addEventListener('visibilitychange', pump);
    const observer = new MutationObserver(entries => { if (entries.some(e => e.target.matches('dialog,[aria-modal],[role="dialog"],#license-overlay'))) void pump(); });
    observer.observe(document.body, {subtree:true,attributes:true,attributeFilter:['open','hidden']});
    window.desktopWindow?.onVisible(() => { visible = true; void pump(); });
    async function load() {
      if (stopped) return;
      try { data = await api('/api/announcements', {}, 'announcements', 4000); if (!Array.isArray(data?.announcements)) data = {announcements:[]}; void pump(); } catch (_) {}
    }
    const changed = () => void load();
    window.addEventListener('deep-legends:announcements-changed', changed);
    const timer = setInterval(load, 3600000);
    function stop() {
      stopped = true; clearInterval(timer); observer.disconnect(); button.removeEventListener('click', click);
      window.removeEventListener('deep-legends:gameflow', flow); window.removeEventListener('deep-legends:modal-idle', pump); window.removeEventListener('deep-legends:announcements-changed', changed);
      document.removeEventListener('focusout', focus); document.removeEventListener('visibilitychange', pump);
    }
    window.addEventListener('beforeunload', stop, {once:true});
    void api('/api/gameplay/phase', {}, 'announcements-phase', 2000).then(result => { if (phase==='unknown') phase=result?.phase || 'None'; }).catch(() => { if (phase==='unknown') phase='None'; }).finally(load);
  }

  initAnnouncements();

  function topbarOverflows(bar) {
    const bounds = bar.getBoundingClientRect();
    const style = getComputedStyle(bar), scale = bounds.width / bar.offsetWidth || 1;
    const left = bounds.left + parseFloat(style.paddingLeft) * scale;
    const right = bounds.right - parseFloat(style.paddingRight) * scale;
    if ([...bar.children].some(n => { const b = n.getBoundingClientRect(); return b.width && (b.left < left - 1 || b.right > right + 1); })) return true;
    const search = bar.querySelector('.player-search');
    if (search.scrollWidth > search.clientWidth + 1) return true;
    const buttons = [...bar.querySelectorAll('.player-search-region > button,.player-search-fields > button,.topbar-actions > button')].map(n => n.getBoundingClientRect()).filter(b => b.width && b.height);
    return buttons.some((a, i) => buttons.slice(i + 1).some(b => Math.min(a.right,b.right) - Math.max(a.left,b.left) > .5 && Math.min(a.bottom,b.bottom) - Math.max(a.top,b.top) > .5));
  }

  function setupTopbarCompact() {
    const bar = document.querySelector('.topbar');
    if (!bar) return;
    let frame = 0;
    bar.dataset.topbarCompact = '0';
    const schedule = () => {
      if (frame) return;
      bar.dataset.topbarSettled = 'false';
      frame = requestAnimationFrame(measure);
    };
    const measure = () => {
      frame = 0;
      const level = Number(bar.dataset.topbarCompact);
      let next = level;
      const bounds = bar.getBoundingClientRect(), scale = bounds.width / bar.offsetWidth || 1;
      if (topbarOverflows(bar)) next = Math.min(3, level + 1);
      else if (level) {
        const probe = bar.cloneNode(true);
        let width = bar.offsetWidth - 24 / scale;
        probe.dataset.topbarCompact = String(level - 1);
        probe.inert = true; probe.setAttribute('aria-hidden','true');
        probe.style.cssText = `position:fixed;left:-10000px;top:0;visibility:hidden;width:${Math.max(0,width)}px;zoom:1;`;
        bar.parentElement.append(probe);
        try { if (!topbarOverflows(probe)) next--; } finally { probe.remove(); }
      }
      if (next !== level) {
        bar.dataset.topbarCompact = String(next);
        schedule();
      } else bar.dataset.topbarSettled = 'true';
    };
    bar.addEventListener('topbar-layout', schedule);
    bar.addEventListener('input', schedule);
    window.addEventListener('resize', schedule, {passive:true});
    if (typeof ResizeObserver === 'function') new ResizeObserver(schedule).observe(bar);
    new MutationObserver(schedule).observe(document.documentElement,{attributes:true,attributeFilter:['style','data-sidebar']});
    document.fonts?.ready.then(schedule);
    schedule();
  }

  function setupSearchQueryViewport() {
    const view = el.playerSearchName.closest('.player-search-query');
    if (!view) return;
    const move = left => view.scrollTo({left});
    const max = () => Math.max(0, view.scrollWidth - view.clientWidth);
    view.addEventListener('mousemove', event => {
      if (event.buttons || !max()) return;
      const rect = view.getBoundingClientRect();
      move(max() * Math.max(0, Math.min(1, ((event.clientX - rect.left) / rect.width - .2) / .7)));
    });
    view.addEventListener('mouseleave', () => move(document.activeElement === el.playerSearchTag ? max() : 0));
    view.addEventListener('focusin', event => move(event.target === el.playerSearchTag ? max() : 0));
    if (typeof ResizeObserver === 'function') new ResizeObserver(() => move(document.activeElement === el.playerSearchTag && el.playerSearchTag.value ? max() : 0)).observe(view);
  }

  setupSearchQueryViewport();
  function updateSearchClear() {
    el.playerSearchClear.hidden = !el.playerSearchName.value.trim() && !el.playerSearchTag.value.trim();
    if (el.playerSearchClear.hidden) el.playerSearchName.closest?.('.player-search-query')?.scrollTo?.({left: 0});
    document.querySelector(".topbar")?.dispatchEvent(new window.Event("topbar-layout"));
  }
  el.playerSearchClear.addEventListener("click", () => {
    el.playerSearchName.value = "";
    el.playerSearchTag.value = "";
    updateSearchClear();
    el.playerSearchName.focus();
  });
  // 粘贴时直接覆盖旧内容：无论输入框里是否还留着上一次查询的名称。
  el.playerSearchName.addEventListener("paste", (event) => {
    const text = (event.clipboardData || window.clipboardData)?.getData("text");
    if (!text) return;
    event.preventDefault();
    el.playerSearchName.value = text.trim();
    if (!absorbPastedRiotID(el.playerSearchName)) el.playerSearchName.select();
    updateSearchClear();
  });
  el.playerSearchTag.addEventListener("paste", (event) => {
    const text = (event.clipboardData || window.clipboardData)?.getData("text");
    if (!text) return;
    event.preventDefault();
    if (text.includes("#")) {
      el.playerSearchTag.value = text.trim();
      absorbPastedRiotID(el.playerSearchTag);
    } else {
      el.playerSearchTag.value = text.replace(/#/g, "").trim();
    }
    updateSearchClear();
  });
  el.playerSearchName.addEventListener("input", () => { absorbPastedRiotID(el.playerSearchName); updateSearchClear(); });
  el.playerSearchTag.addEventListener("input", () => {
    if (el.playerSearchTag.value.includes("#")) absorbPastedRiotID(el.playerSearchTag);
    updateSearchClear();
  });
  for (const input of [el.playerSearchName, el.playerSearchTag]) input.addEventListener("keydown", (event) => {
    if (event.key === "Enter") { event.preventDefault(); submitPlayerSearch(); }
  });
  el.playerSearchGo.addEventListener("click", submitPlayerSearch);
  el.sidebarToggle.addEventListener("click", toggleSidebar);
  el.settingsSidebarToggle.addEventListener("click", toggleSidebar);
  el.retryList.addEventListener("click", () => loadSkins(true));
  el.search.addEventListener("input", debounce(() => { state.query = el.search.value; renderItems(); }, 180));
  const closeRarityMenu = () => { el.rarityMenu.hidden = true; el.rarityButton.setAttribute("aria-expanded", "false"); };
  const closeSortMenu = () => { el.sortMenu.hidden = true; el.sortButton.setAttribute("aria-expanded", "false"); };
  el.rarityButton.addEventListener("click", () => { const opening = el.rarityMenu.hidden; el.rarityMenu.hidden = !opening; el.rarityButton.setAttribute("aria-expanded", String(opening)); if (opening) el.rarityMenu.querySelector("button")?.focus(); });
  for (const option of el.rarityMenu.querySelectorAll("[data-rarity]")) option.addEventListener("click", () => toggleQualitySelection(option));
  el.rarityMenu.addEventListener("keydown", (event) => { if (event.key === "Escape") { closeRarityMenu(); el.rarityButton.focus(); } });
  el.sortButton.addEventListener("click", () => {
    const opening = el.sortMenu.hidden;
    el.sortMenu.hidden = !opening;
    el.sortButton.setAttribute("aria-expanded", String(opening));
    if (opening) el.sortMenu.querySelector('[aria-checked="true"]')?.focus();
  });
  el.sortMenu.addEventListener("click", (event) => {
    const option = event.target.closest("[data-sort]");
    if (!option || option.disabled) return;
    el.sort.value = option.dataset.sort;
    el.sort.dispatchEvent(new Event("change"));
    closeSortMenu();
    el.sortButton.focus();
  });
  el.sortMenu.addEventListener("keydown", (event) => { if (event.key === "Escape") { closeSortMenu(); el.sortButton.focus(); } });
  document.addEventListener("click", (event) => {
    if (!event.target.closest(".quality-menu")) closeRarityMenu();
    if (!event.target.closest(".sort-menu-control")) closeSortMenu();
  });
  updateQualityMenu();
  configureSortControls();
  el.sort.addEventListener("change", () => {
    state.sort = el.sort.value;
    state.descending = defaultDescending(state.sort);
    state.acquisitionFallback = false;
    configureSortControls();
    renderItems();
  });
  el.sortDirection.addEventListener("click", () => { state.descending = !state.descending; el.sortDirection.textContent = state.descending ? "降序" : "升序"; el.sortDirection.setAttribute("aria-pressed", String(state.descending)); renderItems(); });

  for (const tab of el.sectionTabs) tab.addEventListener("click", () => activateSection(tab.dataset.section));
  for (const tab of el.favoritesTabs) tab.addEventListener("click", () => activateFavoritesPage(tab.dataset.favoritesPage));
  for (const tab of el.settingsTabs) tab.addEventListener("click", () => activateSettingsPage(tab.dataset.settingsPage));
  for (const tab of el.viewTabs) tab.addEventListener("click", () => activateTab(tab, el.viewTabs, (selected) => {
    resetCollectionControls(selected.dataset.view);
    triggerCollectionRescanIfDirty();
    loadSkins(true);
  }));
  setupTabKeyboard(el.sectionTabs);
  setupTabKeyboard(el.favoritesTabs);
  setupTabKeyboard(el.settingsTabs);
  setupTabKeyboard(el.viewTabs);

  for (const tab of el.poolPageTabs) tab.addEventListener("click", () => activateTab(tab, el.poolPageTabs, (selected) => {
    const page = selected.dataset.poolPage;
    el.poolCatalogPanel.hidden = page !== "catalog";
    el.poolUploadPanel.hidden = page !== "upload";
    el.poolHistoryPanel.hidden = page !== "history";
    if (page === "catalog") loadPoolCatalog();
    if (page === "history" && !state.historyLoaded) loadHistory();
  }));
  for (const tab of el.poolViewTabs) tab.addEventListener("click", () => activateTab(tab, el.poolViewTabs, (selected) => {
    state.poolView = selected.dataset.poolView;
    state.poolQuality = "all";
    el.poolQuality.value = "all";
    renderPoolCatalog();
  }));
  setupTabKeyboard(el.poolPageTabs);
  setupTabKeyboard(el.poolViewTabs);
  el.poolPicker.addEventListener("change", () => selectPool(el.poolPicker.value));
  el.poolSearch.addEventListener("input", debounce(() => { state.poolQuery = el.poolSearch.value; renderPoolCatalog(); }, 150));
  el.poolQuality.addEventListener("change", () => { state.poolQuality = el.poolQuality.value; renderPoolCatalog(); });
  el.poolSort.addEventListener("change", () => { state.poolSort = el.poolSort.value; renderPoolCatalog(); });

  el.showUnownedChromas.addEventListener("change", () => {
    state.showUnownedChromas = el.showUnownedChromas.checked;
    applyChromaVisibility();
  });

  el.showPrestigeChromas.addEventListener("change", () => {
    state.showPrestigeChromas = el.showPrestigeChromas.checked;
    applyChromaVisibility();
  });

  function applyChromaVisibility() {
    if (state.view !== "chromas") return;
    el.grid.classList.toggle("hide-unowned", !state.showUnownedChromas);
    el.grid.classList.toggle("hide-prestige", !state.showPrestigeChromas);
    let visibleCount = 0;
    const heroes = new Set();
    const renderedItems = state.chromaRenderedItems;
    for (const item of renderedItems) {
      if ((!state.showUnownedChromas && !item.owned) || (!state.showPrestigeChromas && item.isPrestige)) continue;
      visibleCount += 1;
      heroes.add(item.championId || item.championName);
    }
    renderListMeta("全部炫彩 ", visibleCount, " 款 · ", heroes.size, " 位英雄", visibleCount !== state.items.length ? [" · 共 ", state.items.length, " 款"] : "");
  }

  el.refreshHistory.addEventListener("click", loadHistory);
  let diagnosticsExportReady = false;
  let diagnosticsExportPending = false;
  let diagnosticsExportID = "";
  let diagnosticsExportSequence = 0;
  function resetDiagnosticsExport() {
    diagnosticsExportReady = false;
    diagnosticsExportID = "";
    el.exportDiagnostics.textContent = "导出诊断日志";
  }
  window.desktopDiagnostics?.onCompleted((exportID) => {
    if (!exportID || exportID !== diagnosticsExportID || state.section !== "settings" || state.settingsPage !== "privacy") return;
    diagnosticsExportReady = true;
    el.exportDiagnostics.textContent = "打开日志文件夹";
  });
  el.exportDiagnostics.addEventListener("click", async (event) => {
    if (!diagnosticsExportReady) {
      event.preventDefault();
      if (diagnosticsExportPending) return;
      diagnosticsExportPending = true;
      const exportID = `${Date.now().toString(36)}-${++diagnosticsExportSequence}`;
      diagnosticsExportID = exportID;
      try { await window.flushFlowDiagnostics?.(); }
      catch (_) { /* An unavailable diagnostic endpoint must not block export. */ }
      finally {
        diagnosticsExportPending = false;
        const link = document.createElement("a");
        link.href = `/api/diagnostics/log?exportId=${encodeURIComponent(exportID)}`;
        link.download = diagnosticExportFilename();
        link.hidden = true;
        document.body.appendChild(link);
        link.click();
        link.remove();
      }
      return;
    }
    event.preventDefault();
    const exportID = diagnosticsExportID;
    try { await window.desktopDiagnostics.openFolder(exportID); }
    catch (_) { showToast("日志文件夹打开失败"); }
    finally { if (diagnosticsExportID === exportID) resetDiagnosticsExport(); }
  });
  el.copyDiagnostics.addEventListener("click", async () => { if (!state.diagnostics) await loadDiagnostics(); if (!state.diagnostics) { showToast("诊断信息尚不可用"); return; } try { await navigator.clipboard.writeText(JSON.stringify(state.diagnostics, null, 2)); showToast("诊断摘要已复制，不包含客户端令牌"); } catch (_) { showToast("浏览器未允许复制，请手动选择内容"); } });

  el.poolImport.addEventListener("submit", async (event) => {
    event.preventDefault();
    const file = el.poolFile.files[0];
    if (!file) return;
    if (file.size > 1024 * 1024) { el.poolImportStatus.textContent = "文件超过 1 MiB"; el.poolImportStatus.classList.add("is-danger"); return; }
    el.poolImportStatus.textContent = "正在校验…"; el.poolImportStatus.classList.remove("is-danger");
    try {
      const content = await file.text();
      let names = [];
      if (file.name.toLocaleLowerCase("en-US").endsWith(".json")) { const parsed = JSON.parse(content); names = Array.isArray(parsed) ? parsed : parsed.names; if (!Array.isArray(names)) throw new Error("JSON 必须是字符串数组或包含 names 数组"); }
      await api("/api/pools/import", { method: "POST", body: JSON.stringify({ name: el.poolName.value, version: el.poolVersion.value, source: el.poolSourceInput.value, content: names.length ? "" : content, names }) }, "pool-import", 15000);
      el.poolImportStatus.textContent = "导入成功";
      el.poolImport.reset();
      await loadPools();
    } catch (error) { el.poolImportStatus.textContent = error.message; el.poolImportStatus.classList.add("is-danger"); }
  });

  async function exitArtworkFullscreen() {
    if (state.fullscreenExitInProgress) return;
    state.fullscreenExitInProgress = true;
    try {
      if (document.fullscreenElement) await document.exitFullscreen().catch(() => {});
      window.desktopTheme?.exitFullscreen?.();
    } finally {
      requestAnimationFrame(() => { state.fullscreenExitInProgress = false; });
    }
  }

  async function closeSkinDialog() {
    ++state.detailGeneration;
    clearTimeout(state.detailMediaTimer);
    // Closing dialogs must clear their image watchdogs.
    clearCardImageWatchdog(el.skinDialogImage);
    // Hidden dialogs remain connected; release exhausted image tasks explicitly.
    el.skinDialogImage.onload = null;
    el.skinDialogImage.onerror = null;
    el.skinDialogImage.removeAttribute("data-queued-src");
    resetVideo(el.skinDialogVideo);
    await exitArtworkFullscreen();
    if (el.skinDialog.open) el.skinDialog.close();
  }

  el.skinDialogClose.addEventListener("click", closeSkinDialog);
  el.skinDialog.addEventListener("close", () => {
    window.desktopTheme?.setModalOpen?.(false);
  });
  el.skinDialog.addEventListener("cancel", (event) => {
    if (!document.fullscreenElement) return;
    event.preventDefault();
    void exitArtworkFullscreen();
  });
  el.skinDialogPrevious.addEventListener("click", () => navigateDetail(-1));
  el.skinDialogNext.addEventListener("click", () => navigateDetail(1));
  el.skinDialogArtwork.addEventListener("click", () => {
    const chroma = state.detailKind === "chroma" ? state.selectedSkin : null;
    if (!chroma?.isPrestige || !chroma.prestigeImageId || !ordinaryChromaImageSources(chroma).length) return;
    const generation = ++state.detailGeneration;
    clearTimeout(state.detailMediaTimer);
    state.detailArtworkMode = state.detailArtworkMode === "prestige" ? "ordinary" : "prestige";
    updateChromaArtworkControl(chroma);
    resetDialogImage(state.detailArtworkMode === "prestige" ? "正在读取臻彩原画…" : "正在读取普通炫彩图…");
    loadSelectedChromaArtwork(chroma, generation);
  });
  el.skinDialogFullscreen.addEventListener("click", async () => {
    try {
      if (document.fullscreenElement) await exitArtworkFullscreen();
      else await el.skinDialogArt.requestFullscreen();
    } catch (_) { showToast("当前窗口不支持全屏查看"); }
  });
  document.addEventListener("fullscreenchange", () => {
    const active = document.fullscreenElement === el.skinDialogArt;
    if (active) state.artworkFullscreenAt = Date.now();
    window.reportFlowDiagnostic?.("blocking_state_client", active ? "show" : "hide", { source: "artwork_fullscreen", durationMs: active ? 0 : Date.now() - (state.artworkFullscreenAt || Date.now()) });
    el.skinDialogFullscreen.classList.toggle("is-active", active);
    el.skinDialogFullscreen.setAttribute("aria-label", active ? "退出全屏" : "全屏查看原画");
    el.skinDialogFullscreen.dataset.tooltip = active ? "退出全屏" : "全屏查看原画";
    if (!active && !state.fullscreenExitInProgress) window.desktopTheme?.exitFullscreen?.();
  });
  document.addEventListener("keydown", (event) => {
    if (!el.skinDialog.open || event.altKey || event.ctrlKey || event.metaKey) return;
    if (event.key === "ArrowLeft") { event.preventDefault(); navigateDetail(-1); }
    if (event.key === "ArrowRight") { event.preventDefault(); navigateDetail(1); }
  });
  el.skinDialog.addEventListener("click", (event) => { if (event.target === el.skinDialog) void closeSkinDialog(); });
  for (const eventName of ["dblclick", "selectstart"]) el.skinDialogArt.addEventListener(eventName, (event) => event.preventDefault());
  el.copySkinId.addEventListener("click", async () => { if (!state.selectedSkin) return; const label = state.detailKind === "chroma" ? "炫彩 ID" : "皮肤 ID"; try { await navigator.clipboard.writeText(String(state.selectedSkin.id)); showToast(`${label} 已复制`); } catch (_) { showToast(`${label}：${state.selectedSkin.id}`); } });
  document.addEventListener("visibilitychange", () => {
    if (document.hidden) {
      clearTimeout(state.statusTimer);
      state.controllers.get("status")?.abort();
      return;
    }
    clearTimeout(state.liveUpdateTimer);
    state.liveUpdateTimer = 0;
    if (state.liveUpdateSlices.size) void flushLiveUpdateSlices();
    else void refreshStatus(false);
  });

  function debounce(callback, delay) { let timer = 0; return (...args) => { clearTimeout(timer); timer = setTimeout(() => callback(...args), delay); }; }

  async function flushLiveUpdateSlices() {
    if (typeof document !== "undefined" && document.hidden) return;
    const slices = new Set(state.liveUpdateSlices);
	state.liveUpdateSlices.clear();
	if (!slices.size || state.destroyed) return;
	if (slices.has("status")) await refreshStatus(slices.has("resync"));
	if (slices.has("overview-player") && state.clientView?.state === "ready") {
	  window.dispatchEvent(new CustomEvent("deep-legends:overview-player", { detail: { summoner: state.clientView.summoner || {} } }));
	}
	if (slices.has("collection") && !slices.has("status") && state.section === "favorites" && state.favoritesPage === "collection") await loadSkins(true);
	if (slices.has("account") && !slices.has("resync") && state.section === "favorites" && state.favoritesPage === "account") await loadAccount();
	if (slices.has("pools") && !slices.has("status") && state.section === "favorites" && state.favoritesPage === "pools") await loadPools();
  }

  function queueLiveUpdateSlices(slices) {
	for (const slice of slices || []) state.liveUpdateSlices.add(slice);
	if (!state.liveUpdateSlices.size) return;
	if (state.liveUpdateTimer) return;
	state.liveUpdateTimer = setTimeout(() => {
	  state.liveUpdateTimer = 0;
	  void flushLiveUpdateSlices();
	}, 180);
  }

  function resyncLiveState() {
    state.accountLoaded = false;
    state.poolsLoaded = false;
    state.skinsCache?.clear();
    queueLiveUpdateSlices(["status", "resync"]);
    for (const name of ["friends-updated", "claim-changed", "facade-changed", "resync"]) {
      window.dispatchEvent(new CustomEvent(`deep-legends:${name}`));
    }
  }

  function gameplayEventDetail(payload) {
    if (payload === "champselect:changed") return { changed: true };
    if (typeof payload !== "string" || !payload.startsWith("gameflow:")) return null;
    const value = payload.slice(9);
    if (!value.startsWith("{")) return { phase: value };
    try {
      const detail = JSON.parse(value);
      if (typeof detail.phase !== "string") return null;
      const gameId = Number(detail.gameId);
      return { phase: detail.phase, gameId: Number.isSafeInteger(gameId) && gameId > 0 ? gameId : 0 };
    } catch (_) { return null; }
  }

  function setupLiveUpdates() {
    if (!("EventSource" in window) || state.destroyed || state.backendExited) return;
    clearTimeout(state.eventReconnectTimer);
    state.eventSource?.close();
    const source = new EventSource("/api/events");
    state.eventSource = source;
    const liveFrame = () => {
      if (state.destroyed || state.eventSource !== source) return;
      window.dispatchEvent(new CustomEvent("deep-legends:live-frame"));
    };
    source.addEventListener?.("heartbeat", liveFrame);
    source.addEventListener?.("update:status", (event) => {
      liveFrame();
      if (state.destroyed || state.eventSource !== source) return;
      try {
        const status = JSON.parse(event.data);
        updateUI.statusEventRevision++;
        renderUpdateStatus(status);
      } catch (_) {}
    });
    source.addEventListener?.("update:progress", (event) => {
      liveFrame();
      if (state.destroyed || state.eventSource !== source || !updateUI.status) return;
      try { renderUpdateStatus({ ...updateUI.status, progress: JSON.parse(event.data) }); } catch (_) {}
    });
    source.onopen = () => { if (state.eventSource === source) state.eventReconnectDelay = 1000; };
    source.onmessage = (event) => {
      if (state.destroyed || state.eventSource !== source) return;
      liveFrame();
      if (event.data === "ready") {
        if (state.liveEventsReady) resyncLiveState();
        state.liveEventsReady = true;
        return;
      }
      if (event.data === "connection-state" || event.data === "summoner-updated") {
        window.dispatchEvent(new CustomEvent("deep-legends:client-state-changed"));
        return;
      }
      if (event.data === "riot-key-updated") { window.dispatchEvent(new CustomEvent("deep-legends:riot-key-updated")); void loadRiotKeySettings(); return; }
      if (event.data === "pro-runes") { window.dispatchEvent(new CustomEvent("deep-legends:pro-runes")); return; }
      if (event.data === "resync-required") { resyncLiveState(); return; }
	  if (typeof event.data === "string" && event.data.startsWith("{")) {
		try {
		  const detail = JSON.parse(event.data);
 if(detail?.type === "auto-config"){ window.deepLegendsAutoConfigState = detail.state; window.dispatchEvent(new CustomEvent("deep-legends:auto-config",{detail:detail.state})); return; }
          if(detail?.type === "network-proxy-state"){void loadChampionNetworkStatus();return;}
          if(detail?.type === "client-cold-window") {window.deepLegendsPerformance?.startColdRequestWindow?.(detail.processAt);return;}
          if (detail?.type === "client-view") { try { acceptClientView(detail); } catch (error) { reportStatusRenderFailed(error, "acceptClientView"); } return; }
		  if (detail?.type === "champselect-lite") { window.dispatchEvent(new CustomEvent("deep-legends:champselect-lite", { detail })); return; }
		  if (detail?.type === "live-player-progress") { window.dispatchEvent(new CustomEvent("deep-legends:live-player-progress", { detail })); return; }
          if(detail?.type==='history-service-recovered'){window.dispatchEvent(new CustomEvent('deep-legends:history-service-recovered',{detail}));return;}
          if(detail?.type==='collection-new-skins'){window.deepLegendsCollectionNewItems?.newSkins(detail);window.reportFlowDiagnostic?.('collection_new_marker','skin',{latency_ms:Math.max(0,Date.now()-Number(detail.at || Date.now())),source:'event'});return;}
          if(detail?.type==='patch-notes-changed'){window.dispatchEvent(new CustomEvent('deep-legends:patch-notes-changed'));return;}
          if(detail?.type==='mayhem-data-changed'){window.dispatchEvent(new CustomEvent('deep-legends:mayhem-data-changed'));return;}
          if(detail?.type==='mayhem-assist-changed'){window.deepLegendsMayhemAssist?.apply(detail.mayhemAssist);return;}
          if (detail?.type === "ladder-updated") { window.dispatchEvent(new CustomEvent("deep-legends:ladder-updated", { detail })); return; }
          if(detail?.type==='announcements-changed'){window.dispatchEvent(new CustomEvent('deep-legends:announcements-changed'));return;}
		  const slices = LIVE_UPDATE_STATE_SLICES[detail?.type] || [];
		  if (slices.includes("riot-relay-recovered")) window.dispatchEvent(new CustomEvent("deep-legends:riot-relay-recovered", {detail}));
          if (slices.includes("lp-recorded")) window.dispatchEvent(new CustomEvent("deep-legends:lp-recorded", {detail}));
          if (slices.includes("overview-matches")) window.dispatchEvent(new CustomEvent("deep-legends:overview-matches", {detail}));
          if (slices.includes("overview-season")) window.dispatchEvent(new CustomEvent("deep-legends:season-progress", { detail }));
		  if (slices.includes("overview-ranks")) window.dispatchEvent(new CustomEvent("deep-legends:overview-incremental", { detail }));
		  if (slices.length) return;
		} catch (_) {}
	  }
      if (typeof event.data === "string" && event.data.startsWith("watch:")) {
        window.dispatchEvent(new CustomEvent("deep-legends:watch", { detail: { event: event.data } }));
        return;
      }
      if (event.data === "claim:changed") {
        state.accountLoaded = false;
        window.dispatchEvent(new CustomEvent("deep-legends:claim-changed"));
        return;
      }
	  if (event.data === "facade:changed") {
		window.dispatchEvent(new CustomEvent("deep-legends:facade-changed"));
		return;
	  }
      if (event.data === "live-post-game-reveal") {
        window.dispatchEvent(new CustomEvent("deep-legends:post-game-reveal"));
        return;
      }
      // 对局阶段事件只转发给对局模块（“对局”页签的新对局提示灯），不触发全量刷新。
      if (typeof event.data === "string" && (event.data.startsWith("gameflow:") || event.data === "champselect:changed")) {
        const detail = gameplayEventDetail(event.data);
        if (!detail) return;
        window.dispatchEvent(new CustomEvent("deep-legends:gameflow", { detail }));
        return;
      }
      if (typeof event.data === "string" && event.data.startsWith("convenience:")) {
        const messages = { "convenience:accept": "已自动接受对局", "convenience:play-again": "已再来一局", "convenience:reconnect": "已重新连接对局" };
        if (messages[event.data]) showToast(messages[event.data]);
        return;
      }
      // 好友状态事件只转发给好友面板模块，不触发全量状态刷新。
	  const slices = LIVE_UPDATE_STATE_SLICES[event.data] || [];
	  if (slices.includes("friends")) {
        window.dispatchEvent(new CustomEvent("deep-legends:friends-updated"));
        return;
      }
	  if (!slices.length) return;
	  if (slices.includes("account")) state.accountLoaded = false;
      // 只在首次连接（快照尚未就绪）时展示全屏读取遮罩；客户端事件触发的
      // 后台刷新静默进行，避免总览等页面每隔几秒被遮罩闪一下。
      if (event.data === "refresh-started" && state.status?.connected && !(state.status?.identityReady ?? state.status?.snapshotReady)) {
        updateReadingOverlay();
      }
	  queueLiveUpdateSlices(slices);
    };
	source.onerror = () => {
	  if (state.destroyed || state.eventSource !== source) return;
	  if (state.status) state.status = { ...state.status, eventStream: false };
	  if (el.accountLiveState) {
		el.accountLiveState.textContent = "实时连接已中断";
		el.accountLiveState.className = "state-chip";
	  }
	  window.dispatchEvent(new CustomEvent("deep-legends:live-disconnected"));
	  queueLiveUpdateSlices(["status"]);
	  if (source.readyState === EventSource.CLOSED) {
		state.eventSource = null;
		const delay = state.eventReconnectDelay;
		state.eventReconnectDelay = Math.min(30000, Math.max(1000, delay * 2));
		clearTimeout(state.eventReconnectTimer);
		state.eventReconnectTimer = setTimeout(setupLiveUpdates, delay);
	  }
	};
  }

  function renderUpdateNotes(notes) {
    const escaped = escapeHTML(String(notes || ""));
    const inline = (line) => line.split(/(`[^`\n]+`|\[[^\]\n]+\]\([^\s)\n]+\)|\*\*[^*\n]+\*\*)/g).map((part) => {
      if (part.startsWith("`") && part.endsWith("`")) return `<code>${part.slice(1, -1)}</code>`;
      if (part.startsWith("**") && part.endsWith("**")) return `<strong>${part.slice(2, -2)}</strong>`;
      const link = part.match(/^\[([^\]]+)\]\(([^)]+)\)$/);
      if (link && /^https:\/\//i.test(link[2])) {
        const href = link[2].replace(/"/g, "&quot;").replace(/'/g, "&#39;");
        return `<a href="${href}" target="_blank" rel="noopener noreferrer">${link[1]}</a>`;
      }
      return part;
    }).join("");
    const result = [];
    let list = false;
    for (const line of escaped.split(/\r?\n/)) {
      const item = line.match(/^[-*] (.*)$/);
      if (item) {
        if (!list) result.push("<ul>");
        list = true;
        result.push(`<li>${inline(item[1])}</li>`);
        continue;
      }
      if (list) { result.push("</ul>"); list = false; }
      if (line.startsWith("### ")) result.push(`<h3>${inline(line.slice(4))}</h3>`);
      else if (line) result.push(`<p>${inline(line)}</p>`);
    }
    if (list) result.push("</ul>");
    return result.join("");
  }

  function updateBytes(value) {
    const bytes = Math.max(0, Number(value) || 0);
    return bytes < 1024 * 1024 ? `${(bytes / 1024).toFixed(1)} KB` : `${(bytes / 1024 / 1024).toFixed(1)} MB`;
  }

  function renderUpdateStatus(status) {
    updateUI.status = status || { supported: false, state: "idle" };
    const current = updateUI.status;
    renderManualUpdateCheck();
    const visible = current.supported && ["available", "downloading", "verifying", "ready", "applying", "failed"].includes(current.state) && !!current.latest;
    el.updateButton.hidden = !visible;
    if (!visible) { renderUpdateReadyToast(); finishManualUpdateCheck(); return; }
    const manual = current.installTargetBlocked === true;
    const busy = ["downloading", "verifying"].includes(current.state);
    const ready = current.state === "ready" || current.state === "applying";
    const progress = current.progress || {};
    const percent = Math.max(0, Math.min(100, Math.floor(100 * (Number(progress.receivedBytes) || 0) / (Number(progress.totalBytes) || current.sizeBytes || 1))));
    el.updateButton.classList.toggle("busy", busy && !manual);
    el.updateButton.classList.toggle("ready", ready && !manual);
    if (current.state === "available" && updateUI.announced !== current.latest && updateUI.seen !== current.latest) {
      el.updateButton.classList.add("fresh");
      updateUI.announced = current.latest;
    }
    el.updateButton.querySelector(".dot").hidden = !(current.state === "ready" || current.state === "available" && updateUI.seen !== current.latest);
    el.updateButton.querySelector(".update-border-progress").setAttribute("stroke-dashoffset", String(100 * (1 - percent / 100)));
    const tooltip = manual ? `有新版本 ${current.latest}` : busy ? `正在下载新版本 ${percent}%` : ready ? "新版本已下载，点击升级" : `有新版本 ${current.latest}`;
    el.updateButton.dataset.tooltip = tooltip;
    el.updateButton.setAttribute("aria-label", tooltip);
    renderUpdateDialog();
    renderUpdateReadyToast();
    finishManualUpdateCheck();
  }

  function manualUpdateCheckBlocked() {
    const current = updateUI.status || {};
    return current.supported !== true || updateUI.checkPending || updateUI.pending || current.checking
      || ["checking", "downloading", "verifying", "applying"].includes(current.state);
  }

  function renderManualUpdateCheck() {
    const current = updateUI.status || {};
    el.settingsUpdateCheck.hidden = current.supported !== true;
    el.settingsUpdateCheck.disabled = Boolean(manualUpdateCheckBlocked());
    const checking = updateUI.checkPending || current.checking || current.state === "checking";
    el.settingsUpdateCheck.textContent = checking ? "正在检查…" : "检查更新";
    el.settingsUpdateCheck.setAttribute("aria-busy", String(Boolean(checking)));
  }

  function showUpdateCheckFeedback(message, failed=false) {
    clearTimeout(updateUI.feedbackTimer);
    el.settingsUpdateFeedback.textContent = message;
    el.settingsUpdateFeedback.classList.toggle("is-danger", failed);
    if (message) updateUI.feedbackTimer = setTimeout(() => { el.settingsUpdateFeedback.textContent = ""; }, 5000);
  }

  function finishManualUpdateCheck() {
    const current = updateUI.status || {};
    if (!updateUI.checkPending || updateUI.checkRequestPending || current.checking || current.state === "checking") return;
    updateUI.checkPending = false;
    if (current.error) showUpdateCheckFeedback(current.error,true);
    else if (current.supported && current.latest && ["available", "downloading", "verifying", "ready", "applying", "failed"].includes(current.state)) openUpdateDialog();
    else if (current.supported && current.state === "idle") showUpdateCheckFeedback("已是最新版本");
    renderManualUpdateCheck();
    if (el.updateDialog.open) renderUpdateDialog();
  }

  async function checkForUpdates() {
    if (manualUpdateCheckBlocked()) return;
    updateUI.checkPending = true;
    updateUI.checkRequestPending = true;
    const revision = updateUI.statusEventRevision;
    showUpdateCheckFeedback("");
    renderManualUpdateCheck();
    if (el.updateDialog.open) renderUpdateDialog();
    try {
      const result = await api("/api/update/check", { method: "POST" }, "update-check", 30000);
      // Check() starts asynchronously. SSE may finish before this HTTP response;
      // never replace that newer result with a late 'checking' acknowledgement.
      if (result && updateUI.statusEventRevision === revision) renderUpdateStatus(result);
    } catch (error) {
      updateUI.checkPending = false;
      if (!state.destroyed) showUpdateCheckFeedback(`检查失败：${error.message}`,true);
    } finally {
      updateUI.checkRequestPending = false;
      finishManualUpdateCheck();
      renderManualUpdateCheck();
      if (el.updateDialog.open) renderUpdateDialog();
    }
  }

  function openUpdateDialog() {
    if (!updateUI.status?.supported) return;
    updateUI.seen = updateUI.status.latest;
    savePreference("update-viewed", updateUI.seen);
    el.updateButton.classList.remove("fresh");
    el.updateReadyToast.hidden = true;
    if(document.getElementById('announcements-dialog')?.open){window.addEventListener('deep-legends:modal-idle',openUpdateDialog,{once:true});return;}
    if (!el.updateDialog.open) el.updateDialog.showModal();
    renderUpdateStatus(updateUI.status);
    void api("/api/gameplay/phase", {}, "update-gameflow", 300).then((value) => { updateUI.phase = value.phase; renderUpdateDialog(); }).catch(() => {});
  }

  function renderUpdateDialog() {
    const current = updateUI.status || {};
    const manual = current.installTargetBlocked === true;
    const busy = ["downloading", "verifying"].includes(current.state);
    const paused = busy && current.predownloadPaused === true;
    const ready = current.state === "ready" || current.state === "applying";
    const failed = current.state === "failed";
    const notesText = String(current.notes || "").trim();
    const notesHtml = notesText ? renderUpdateNotes(current.notes) : "";
    const notesKey = `${String(current.latest || "")}\0${String(current.notes || "")}`;
    el.updateNotes.parentElement.hidden = (failed && !manual) || !notesHtml;
    el.updateDialogTitle.textContent = manual ? "发现新版本" : (current.state === "applying" || updateUI.startingInstaller) ? "正在启动升级程序…" : ready ? "准备就绪" : current.state === "verifying" ? "正在校验安装包" : busy ? "正在下载新版本" : failed ? "升级未完成" : "发现新版本";
    el.updateDialog.querySelector(".from").textContent = `当前 ${current.current || ""}`;
    el.updateDialog.querySelector(".to").textContent = current.latest || "";
    // 仅当目标版本或更新内容变化时才重写节点，避免下载进度刷新重置滚动位置。
    if (updateUI.renderedNotesKey !== notesKey) {
      updateUI.renderedNotesKey = notesKey;
      el.updateNotes.innerHTML = notesHtml;
    }
    const date = new Date(current.publishedAt);
    const published = Number.isNaN(date.getTime()) ? "—" : date.toLocaleDateString("zh-CN", { year: "numeric", month: "2-digit", day: "2-digit" }).replaceAll("/", "-");
    el.updateMeta.innerHTML = ready && !manual ? `<span>已校验 <b>SHA-256</b></span><i class="sep"></i><span>${updateBytes(current.sizeBytes)}</span>` : `<span>安装包 <b>${updateBytes(current.sizeBytes)}</b></span><i class="sep"></i><span>发布于 <b>${published}</b></span><i class="sep"></i><span>来源 GitHub</span>`;
    el.updateMeta.hidden = (busy || failed) && !manual;
    el.updateProgress.hidden = !busy || manual;
    const progress = current.progress || {};
    const percent = Math.max(0, Math.min(100, Math.floor(100 * (Number(progress.receivedBytes) || 0) / (Number(progress.totalBytes) || current.sizeBytes || 1))));
    el.updateProgressPercent.textContent = `${percent}%`;
    el.updateProgressFill.style.width = `${percent}%`;
    el.updateProgress.querySelector('[role="progressbar"]').setAttribute("aria-valuenow", String(percent));
    const remaining = progress.bytesPerSecond > 0 ? updateETA(progress.etaSeconds) : "正在连接下载线路…";
    el.updateProgressHint.textContent = paused
      ? `${updateBytes(progress.receivedBytes)} / ${updateBytes(progress.totalBytes || current.sizeBytes)} · 对局期间已暂停`
      : progress.selectingSource ? "正在选择最快的下载线路…" : current.state === "verifying" ? "下载完成，正在校验 SHA-256…" : `${updateBytes(progress.receivedBytes)} / ${updateBytes(progress.totalBytes || current.sizeBytes)} · ${updateBytes(progress.bytesPerSecond)}/s · ${remaining}`;
    const warning = ["InProgress", "ChampSelect"].includes(updateUI.phase) ? "你正在对局中，建议打完再升级" : "";
    el.updateAlert.textContent = [current.installTargetBlocked ? "安装位置无法确认，请下载完整安装包" : current.error, warning].filter(Boolean).join("\n");
    el.updateAlert.hidden = !el.updateAlert.textContent;
    el.updateStart.hidden = manual || ready || (busy && !paused);
    el.updateBackground.hidden = !busy;
    el.updateStart.textContent = paused ? "现在下载" : failed ? "重试" : "立即升级";
    el.updateStart.disabled = (busy && !paused) || updateUI.pending || updateUI.checkPending;
    el.updateCancel.hidden = !busy || manual;
    el.updateCancel.disabled = updateUI.pending || updateUI.checkPending;
    el.updateApply.hidden = !ready || manual;
    el.updateApply.disabled = updateUI.pending || updateUI.checkPending || current.state === "applying";
    el.updateLater.hidden = busy && !manual;
    el.updateReleaseLink.hidden = !failed && !manual;
    el.updateReleaseLink.href = "https://github.com/LLYY0418/Deep-Legends/releases";
  }

  function updateETA(value) {
    const seconds = Math.max(0, Math.ceil(Number(value) || 0));
    if (seconds < 60) return `约剩 ${seconds} 秒`;
    if (seconds < 3600) return `约剩 ${Math.floor(seconds / 60)} 分 ${seconds % 60} 秒`;
    return `约剩 ${Math.floor(seconds / 3600)} 小时 ${Math.floor(seconds % 3600 / 60)} 分`;
  }

  function renderUpdateReadyToast() {
    const current = updateUI.status;
    if (current?.state !== "ready" || !current.supported || !current.latest) { el.updateReadyToast.hidden = true; return; }
    if (updateUI.readyAnnounced.has(current.latest)) return;
    updateUI.readyAnnounced.add(current.latest);
    window.desktopUpdate?.ready?.();
    if (el.updateDialog.open) return;
    el.updateReadyTitle.textContent = "新版本下载完成";
    el.updateReadyCopy.textContent = `Deep Legends ${current.latest} 已准备好，升级时软件会自动重启。`;
    el.updateReadyToast.hidden = false;
  }

  async function updateAction(action, fromToast = false) {
    if (updateUI.pending || updateUI.checkPending) return;
    const applyClick = action === "apply" ? Date.now() : 0;
    updateUI.pending = true;
    updateUI.startingInstaller = action === "apply";
    renderManualUpdateCheck();
    renderUpdateDialog();
    try {
      if (action === "apply") {
        const wasInGame = ["InProgress", "ChampSelect"].includes(updateUI.phase);
        try {
          const phase = await api("/api/gameplay/phase", {}, "update-gameflow", 300);
          updateUI.phase = phase.phase;
          // If a game started since opening the dialog, expose the warning
          // before the user confirms again. The button remains enabled.
          if ((fromToast || !wasInGame) && ["InProgress", "ChampSelect"].includes(updateUI.phase)) { openUpdateDialog(); return; }
        } catch (_) {
          if ((fromToast || !wasInGame) && ["InProgress", "ChampSelect"].includes(updateUI.phase)) { openUpdateDialog(); return; }
        }
      }
      const result = await api(`/api/update/${action}`, { method: "POST", ...(applyClick ? { body: JSON.stringify({applyClick}) } : {}) }, "update-action", 30000);
      if (result) renderUpdateStatus(result);
    } catch (error) {
      renderUpdateStatus({ ...updateUI.status, state: "failed", error: error.message });
    } finally {
      updateUI.pending = false;
      updateUI.startingInstaller = false;
      renderManualUpdateCheck();
      renderUpdateDialog();
    }
  }

  function setupUpdateEvents() {
    el.updateButton.addEventListener("animationend", () => el.updateButton.classList.remove("fresh"));
    el.updateButton.addEventListener("click", openUpdateDialog);
    el.settingsUpdateCheck.addEventListener("click", () => void checkForUpdates());
    el.updateDialogClose.addEventListener("click", () => el.updateDialog.close());
    el.updateLater.addEventListener("click", () => el.updateDialog.close());
    el.updateBackground.addEventListener("click", () => el.updateDialog.close());
    el.updateReadyLater.addEventListener("click", () => { el.updateReadyToast.hidden = true; });
    el.updateReadyApply.addEventListener("click", () => { el.updateReadyToast.hidden = true; void updateAction("apply", true); });
    el.updateStart.addEventListener("click", () => void updateAction("download"));
    el.updateCancel.addEventListener("click", () => void updateAction("cancel"));
    el.updateApply.addEventListener("click", () => void updateAction("apply"));
    window.addEventListener("deep-legends:gameflow", (event) => {
      if (event.detail?.phase) { updateUI.phase = event.detail.phase; if (el.updateDialog.open) renderUpdateDialog(); }
    });
    renderUpdateStatus(null);
  }

  function setupScrollControls() {
    let frame = 0;
    const update = () => {
      frame = 0;
      el.backToTop.hidden = el.appScroll.scrollTop < Math.max(360, el.appScroll.clientHeight * 0.65);
    };
    el.appScroll.addEventListener("scroll", () => {
      if (!frame) frame = requestAnimationFrame(update);
    }, { passive: true });
    el.backToTop.addEventListener("click", () => {
      const reducedMotion = window.matchMedia("(prefers-reduced-motion: reduce)").matches;
      el.appScroll.scrollTo({ top: 0, behavior: reducedMotion ? "auto" : "smooth" });
    });
    update();
  }

  function setupFloatingTooltips() {
    const tooltip = document.createElement("div");
    tooltip.id = "global-tooltip";
    tooltip.className = "global-tooltip";
    tooltip.setAttribute("role", "tooltip");
    tooltip.hidden = true;
    if(typeof tooltip.showPopover==='function')tooltip.setAttribute('popover','manual');
    document.body.append(tooltip);
    let anchor = null;
    let frame = 0;
    let stopLifecycle=null;
    let pointerSuppressedAnchor = null;
    let pointerSuppressedPoint = null;

    const clearPointerSuppression = () => {
      pointerSuppressedAnchor = null;
      pointerSuppressedPoint = null;
    };

    const rawTargetOf = (node) => node instanceof Element ? node.closest("[data-tooltip]") : null;
    const overflowTarget = (next) => {
      const selector = next?.dataset.tooltipOverflow;
      if (!selector) return null;
      if (selector === "self") return next;
      try { return next.querySelector(selector); } catch (_) { return null; }
    };
    const targetOf = (node) => {
      const next = rawTargetOf(node);
      const compactSidebar = document.documentElement.dataset.sidebar === "collapsed"
        || window.matchMedia("(max-width: 820px)").matches;
      const sidebarAnchor = next?.dataset.sidebarTooltip !== undefined;
      if (sidebarAnchor && compactSidebar) return next;
      const sidebarTooltipHidden = sidebarAnchor && !compactSidebar;
      if (sidebarTooltipHidden) return null;
      if (!next?.dataset.tooltipOverflow) return next;
      const target = overflowTarget(next);
      return target && (target.scrollWidth > target.clientWidth + 1 || target.scrollHeight > target.clientHeight + 1) ? next : null;
    };
    const hide = () => {
      stopLifecycle?.();stopLifecycle=null;
      if (frame) cancelAnimationFrame(frame);
      frame = 0;
      if (anchor?.getAttribute("aria-describedby") === tooltip.id) anchor.removeAttribute("aria-describedby");
      anchor = null;
      delete tooltip.dataset.shown;
      tooltip.hidden = true;
      if(typeof tooltip.hidePopover==='function' && tooltip.matches(':popover-open'))tooltip.hidePopover();
      if(tooltip.parentElement!==document.body)document.body.append(tooltip);
      tooltip.style.zoom='';
    };
    window.addEventListener("deep-legends:privacy-changed",()=>{hide();tooltip.replaceChildren();});
    const position = () => {
      frame = 0;
      if (!anchor?.isConnected || tooltip.hidden || !targetOf(anchor)) { hide(); return; }
      const rect = anchor.getBoundingClientRect();
      const viewportPadding = 12;
      const gap = 8;
      let scale=1;
      for(let node=tooltip;node;node=node.parentElement)scale*=Number(tooltip.ownerDocument.defaultView.getComputedStyle(node).zoom) || 1;
      const width = tooltip.offsetWidth*scale;
      const height = tooltip.offsetHeight*scale;
      if (anchor.dataset.tooltipSide === "menu") {
        const boundary = anchor.closest(".region-menu")?.getBoundingClientRect() || rect;
        const fitsRight = window.innerWidth - boundary.right >= width + gap + viewportPadding;
        const fitsLeft = boundary.left >= width + gap + viewportPadding;
        if (fitsRight || fitsLeft) {
          const left = fitsRight ? boundary.right + gap : boundary.left - width - gap;
          const top = Math.min(window.innerHeight - height - viewportPadding, Math.max(viewportPadding, rect.top + rect.height / 2 - height / 2));
          tooltip.dataset.placement = fitsRight ? "right" : "left";
          tooltip.style.left = `${Math.round(left/scale)}px`;
          tooltip.style.top = `${Math.round(top/scale)}px`;
          tooltip.dataset.shown = "true";
          return;
        }
      }
      const left = Math.min(window.innerWidth - width - viewportPadding, Math.max(viewportPadding, rect.left + rect.width / 2 - width / 2));
      const fitsAbove = rect.top >= height + gap + viewportPadding;
      const top = fitsAbove ? rect.top - height - gap : Math.min(window.innerHeight - height - viewportPadding, rect.bottom + gap);
      tooltip.dataset.placement = fitsAbove ? "top" : "bottom";
      tooltip.style.left = `${Math.round(left/scale)}px`;
      tooltip.style.top = `${Math.round(Math.max(viewportPadding, top)/scale)}px`;
      tooltip.dataset.shown = "true";
    };
    const show = (next) => {
      const content = String(next?.dataset.tooltip || "").trim();
      if (!content || !targetOf(next)) { hide(); return; }
      const host=next.closest('dialog[open]') || document.body;
      if(tooltip.parentElement!==host){
        if(typeof tooltip.hidePopover==='function' && tooltip.matches(':popover-open'))tooltip.hidePopover();
        host.append(tooltip);
      }
      tooltip.style.zoom=host===document.body?'':'1';
      if (anchor && anchor !== next && anchor.getAttribute("aria-describedby") === tooltip.id) anchor.removeAttribute("aria-describedby");
      anchor = next;
      anchor.setAttribute("aria-describedby", tooltip.id);
      const lineBreak = content.indexOf("\n");
      const title = lineBreak < 0 ? content : content.slice(0, lineBreak);
      const body = lineBreak < 0 ? "" : content.slice(lineBreak + 1).trim();
      const titleNode = document.createElement("strong");
      titleNode.className = "tooltip-title";
      titleNode.textContent = title;
      const children = [titleNode];
      if (body) {
        const bodyNode = document.createElement("span");
        bodyNode.className = "tooltip-body";
        bodyNode.textContent = body;
        children.push(bodyNode);
      }
	  let roster = null;
	  if (next.dataset.tooltipRoster) {
		try {
		  const parsed = JSON.parse(next.dataset.tooltipRoster);
		  if (Array.isArray(parsed) && parsed.length >= 2 && parsed.length <= 18) roster = parsed;
		} catch (_) {}
	  }
	  if (roster) {
		const rosterNode = document.createElement("div");
		rosterNode.className = "tooltip-roster";
		for (const item of roster) {
		  const playerNode = document.createElement("span");
		  playerNode.className = "tooltip-roster-player";
		  const name = document.createElement("span");
		  name.className = "tooltip-roster-name";
		  name.textContent = String(item?.name || "");
		  const iconURL = String(item?.championIconURL || "");
		  const hasIcon = iconURL.startsWith("/api/image?path=");
		  const icon = document.createElement(hasIcon ? "img" : "span");
		  icon.className = "tooltip-roster-icon";
		  icon.setAttribute("aria-hidden", "true");
		  if (hasIcon) {
			icon.alt = "";
			icon.setAttribute("data-queued-src", iconURL);
		  }
		  playerNode.append(icon, name);
		  rosterNode.append(playerNode);
		}
		children.push(rosterNode);
	  }
      let score = null;
      if (next.dataset.tooltipScore) {
        try {
          const parsed = JSON.parse(next.dataset.tooltipScore);
          if (typeof parsed?.value === "string" && Array.isArray(parsed.parts) && parsed.parts.length <= 10
            && parsed.parts.every(part => typeof part.label === "string" && typeof part.value === "string" && Number.isFinite(part.norm) && part.norm >= 0 && part.norm <= 1)) score = parsed;
        } catch (_) {}
      }
      if (score) {
        const header = document.createElement("div");
        header.className = "tooltip-score-header";
        const value = document.createElement("b");
        value.textContent = score.value;
        header.append(titleNode, value);
        children.splice(0, children.length, header);
        for (const part of score.parts) {
          const row = document.createElement("div");
          row.className = "tooltip-score-row";
          const label = document.createElement("span");
          label.textContent = part.label;
          const bar = document.createElement("span");
          bar.className = "tooltip-score-bar";
          const fill = document.createElement("i");
          fill.style.width = `${Math.round(part.norm * 10000) / 100}%`;
          bar.append(fill);
          const raw = document.createElement("b");
          raw.textContent = part.value;
          row.append(label, bar, raw);
          children.push(row);
        }
      }
      tooltip.replaceChildren(...children);
	  tooltip.dataset.layout = score ? "score" : roster ? "roster" : body ? "titled" : "single";
      tooltip.dataset.size = next.dataset.tooltipSize || "";
      delete tooltip.dataset.shown;
      tooltip.hidden = false;
      if(typeof tooltip.showPopover==='function'){if(tooltip.matches(':popover-open'))tooltip.hidePopover();tooltip.showPopover();}
      tooltip.style.left = "0px";
      tooltip.style.top = "0px";
      if (frame) cancelAnimationFrame(frame);
      frame = requestAnimationFrame(position);
      stopLifecycle?.();stopLifecycle=window.deepLegendsFloatingLayers?.watch(next,tooltip,hide);
    };

    window.addEventListener('deep-legends:score-parts',event=>{if(anchor && event.detail?.target===anchor)show(anchor);});
    document.addEventListener("pointerover", (event) => {
      const next = targetOf(event.target);
      if (next && next !== anchor && !pointerSuppressedPoint && next !== pointerSuppressedAnchor) show(next);
    });
    document.addEventListener("pointerdown", (event) => {
      const current = rawTargetOf(event.target);
      if (!current || current !== anchor) return;
      pointerSuppressedAnchor = current;
      pointerSuppressedPoint = { x: Number(event.clientX), y: Number(event.clientY) };
      hide();
    });
    document.addEventListener("pointermove", (event) => {
      if (!pointerSuppressedPoint) return;
      const distance = Math.hypot(Number(event.clientX) - pointerSuppressedPoint.x, Number(event.clientY) - pointerSuppressedPoint.y);
      if (!Number.isFinite(distance) || distance <= 4) return;
      clearPointerSuppression();
      const next = targetOf(event.target);
      if (next) show(next);
    }, { passive: true });
    document.addEventListener("pointerout", (event) => {
      const current = rawTargetOf(event.target);
      if (!current || (event.relatedTarget instanceof Node && current.contains(event.relatedTarget))) return;
      if (pointerSuppressedAnchor === current && current.isConnected) clearPointerSuppression();
      if (tooltip.contains(event.relatedTarget)) return;
      if (current !== anchor || (document.activeElement === current && current.matches(":focus-visible"))) return;
      hide();
    });
    document.addEventListener("focusin", (event) => {
      const next = targetOf(event.target);
      if (next?.matches(":focus-visible") && !pointerSuppressedPoint && next !== pointerSuppressedAnchor) show(next);
    });
    document.addEventListener("focusout", (event) => {
      if (targetOf(event.target) === anchor) hide();
    });
    document.addEventListener("deep-legends:tooltip-hide", (event) => {
      if (!event.detail?.anchor || event.detail.anchor === anchor) hide();
    });
    document.addEventListener("close",event=>{if(event.target===tooltip.parentElement)hide();},true);
    document.addEventListener("keydown", (event) => {
      clearPointerSuppression();
      if (event.key === "Escape") hide();
    });
    window.addEventListener("resize", () => { if (anchor && !frame) frame = requestAnimationFrame(position); }, { passive: true });
    document.addEventListener("scroll", () => { if (anchor && !frame) frame = requestAnimationFrame(position); }, { passive: true, capture: true });
  }

  // 顶栏右侧为 Windows 桌面壳的系统窗口按钮（最小化/最大化/关闭）预留空间：
  // 仅当窗口控件覆盖层真实存在时按其几何信息计算占位，浏览器与 macOS 壳
  // 中保持 CSS 默认的 10px；全屏时覆盖层隐藏，占位自动归零。
  function setupTitlebarInset() {
    const overlay = navigator.windowControlsOverlay;
    if (!overlay) return;
    const update = () => {
      if (!overlay.visible) {
        document.documentElement.style.removeProperty("--titlebar-inset");
        return;
      }
      const rect = overlay.getTitlebarAreaRect();
      const inset = Math.max(0, Math.round(window.innerWidth - rect.x - rect.width));
      if (inset > 0) document.documentElement.style.setProperty("--titlebar-inset", `calc(${inset + 8}px / var(--ui-zoom,1))`);
      else document.documentElement.style.removeProperty("--titlebar-inset");
    };
    overlay.addEventListener("geometrychange", update);
    window.addEventListener("resize", update, { passive: true });
    update();
  }

  // One-time theme migration preserves subsequent user choices.
  if (!preference("theme-migrated-dark-vault", "")) {
    savePreference("theme", "dark");
    savePreference("theme-migrated-dark-vault", "1");
  }
  applyAppearance();
  applySidebar();
  if (typeof ResizeObserver === "function") new ResizeObserver(applySidebar).observe(document.querySelector(".app-frame"));
  setupTopbarCompact();
  void setupUiScaleSetting();
  setupUpdateEvents();
  setupBackendLifecycle();
  setupScrollControls();
  setupFloatingTooltips();
  setupTitlebarInset();
  window.addEventListener("deep-legends:license", event => {
    if (event.detail.active) {
      void setupShareDirectorySetting();
      setupLiveUpdates();
      void setupChampionNetwork();
      void refreshStatus(true);
    } else {
      clearTimeout(state.statusTimer); clearTimeout(state.liveUpdateTimer); clearTimeout(state.eventReconnectTimer);
      state.eventSource?.close(); state.eventSource = null;
      for (const controller of state.controllers.values()) controller.abort();
      state.controllers.clear();
      clearDisconnectedClientState(); state.status = null; state.items = [];
      state.skinDetailCache.clear(); state.artworkPrefetchCache.clear();
      // Recreate the document to discard every page module's identity, caches
      // and timers. This preserves user preferences and the Go authorization lock.
      window.location.reload();
    }
  });
  void window.deepLegendsLicense?.poll();
  window.addEventListener("deep-legends:self-tab-ready", () => {
    if (!state.status?.connected) return;
    state.selfOverviewReady = true;
    void api("/api/client-launch-overview-ready", { method: "POST" }, "launch-overview-ready").catch(() => {});
    updateReadingOverlay();
  });

})();
