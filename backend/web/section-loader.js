(() => {
  "use strict";

  const modules = { overview: [], favorites: ["favorites-facade"], champions: ["patch-notes", "champions"], "pro-players": ["pro-players"], ladder: ["ladder"], "game-center": ["game-center"], suite: ["patch-notes", "champions", "auto-config", "suite"], settings: ["patch-notes", "champions", "cache-controls", "settings-preferences", "player-tags"], live: ["player-tags", "live-arena", "auto-config-live"] };
  const styles = { "auto-config": ["auto-config"], "auto-config-live": ["auto-config"], "favorites-facade": ["collection"], "patch-notes": ["patch-notes"], "player-tags": ["player-tags"], "settings-preferences": ["settings-preferences"], champions: ["patch-notes", "shared-cards", "champions"], "pro-players": ["pro-players"], ladder: ["ladder"], "game-center": ["game-center"], suite: ["patch-notes", "shared-cards", "champions", "auto-config", "suite"], settings: ["patch-notes", "champions", "settings-preferences"], "live-arena": ["shared-cards", "match-detail", "live-arena"], "live-tactics": ["live-tactics"], "match-details": ["match-detail"], announcements: ["announcements"], "mayhem-live": ["mayhem-live"] };
  const flights = new Map(), ready = new Set(), callbacks = new Map(), snapshots = new Map();
  const styleFlights = new Map(), styleReady = new Set();
  let current = "overview", navigation = {}, generation = 0;
  for (const type of ["deep-legends:status", "deep-legends:gameflow"]) {
    window.addEventListener(type, event => snapshots.set(type, event.detail));
  }
  window.addEventListener("deep-legends:navigate", event => { navigation = event.detail || {}; });

  function loadStyle(name) {
    if (styleReady.has(name)) return Promise.resolve();
    if (styleFlights.has(name)) return styleFlights.get(name);
    const task = new Promise((resolve, reject) => {
      const link = document.createElement("link");
      link.rel = "stylesheet";
      link.href = `/${name}.css`;
      link.dataset.sectionStyle = name;
      link.onload = () => { styleReady.add(name); if (name === "settings-preferences") document.getElementById("settings-panel")?.removeAttribute("data-settings-style-pending"); if (name === "ladder" || name === "game-center") document.getElementById(`${name}-panel`)?.removeAttribute(`data-${name}-style-pending`); styleFlights.delete(name); link.onload = link.onerror = null; resolve(); };
      link.onerror = () => {
        link.remove();
        styleFlights.delete(name);
        window.reportFlowDiagnostic?.("local_request_client", "failed", { endpoint: "section-loader", httpStatus: 0, errorKind: "network" });
        reject(new Error("页面样式加载失败，请重试"));
      };
      if(name === "collection") document.head.insertBefore(link, document.querySelector('link[href="/app.css"]'));
      else document.head.append(link);
    });
    styleFlights.set(name, task);
    return task;
  }

  function load(name) {
    if (ready.has(name)) return Promise.resolve();
    if (flights.has(name)) return flights.get(name);
    const task = (async () => {
      await Promise.all((styles[name] || []).map(loadStyle));
      await new Promise((resolve, reject) => {
        const script = document.createElement("script");
        script.src = `/${name}.js`;
        script.dataset.sectionModule = name;
        script.onload = () => {
          if (!callbacks.has(name)) { script.onerror(); return; }
          ready.add(name);
          script.onload = script.onerror = null;
          resolve();
        };
        script.onerror = () => {
          script.remove();
          flights.delete(name);
          window.reportFlowDiagnostic?.("local_request_client", "failed", { endpoint: "section-loader", httpStatus: 0, errorKind: "network" });
          reject(new Error("页面资源加载失败，请重试"));
        };
        document.head.append(script);
      });
    })().catch(error => { flights.delete(name); throw error; });
    flights.set(name, task);
    return task;
  }

  async function activate(name) {
    current = name;
    const revision = ++generation;
    const needed = modules[name] || [];
    const fresh = needed.filter(module => !ready.has(module));
    const panel = document.getElementById(`${name}-panel`);
    document.querySelectorAll("[data-section-loading]").forEach(node => node.remove());
    if (!fresh.length) return;
    const notice = document.createElement("div");
    notice.className = "notice";
    notice.dataset.sectionLoading = name;
    notice.setAttribute("role", "status");
    notice.textContent = "正在加载页面…";
    if (name !== "ladder") panel?.prepend(notice);
    try {
      // Suite uses the champion search and image helpers. Load those first.
      for (const module of needed) await load(module);
      if (revision !== generation) return;
      notice.remove();
      for (const module of fresh) callbacks.get(module)?.({ detail: { name: current, navigation } });
    } catch (_) {
      if (revision !== generation) return;
      if (!notice.isConnected) panel?.prepend(notice);
      notice.setAttribute("role", "alert");
      notice.textContent = "页面资源加载失败。";
      const retry = document.createElement("button");
      retry.type = "button";
      retry.className = "text-button";
      retry.textContent = "重新加载";
      retry.addEventListener("click", () => { void activate(name); });
      notice.append(retry);
    }
  }

  window.deepLegendsSections = Object.freeze({
    activate,
    load,
    loadStyle,
    register: (name, callback) => callbacks.set(name, callback),
    listen: (type, callback) => {
      window.addEventListener(type, callback);
      if (snapshots.has(type)) callback({ detail: snapshots.get(type) });
    },
  });
})();
