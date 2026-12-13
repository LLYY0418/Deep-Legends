(() => {
  "use strict";

  function overviewShareFileName(tab, state, privacyName) {
    const player = tab?.data?.player || {};
    const playerName = String(state.settings.maskNames ? privacyName(player, { context: "identity" }) : player.gameName || player.displayName || "overview")
      .replace(/[<>:"/\\|?*\x00-\x1f]/g, "-")
      .replace(/[. ]+$/g, "")
      .trim()
      .slice(0, 48) || "overview";
    return `Deep-Legends-${playerName}-${new Date().toISOString().slice(0, 10)}.png`;
  }

  function createOverviewShareMarkup(container, matchLimit, normalizeMatchCount) {
    if (!container?.querySelector(".summoner-strip") || !container.querySelector(".overview-layout")) throw new Error("当前总览还没有可分享的内容。");
    const clone = container.cloneNode(true);
    clone.removeAttribute("id");
    clone.removeAttribute("aria-live");
    clone.classList.add("overview-share-content");
    for (const node of clone.querySelectorAll("[id]")) node.removeAttribute("id");
    for (const node of clone.querySelectorAll("[style]")) node.removeAttribute("style");
    for (const node of clone.querySelectorAll(".overview-share-action, .overview-career-entry, .overview-refreshing, .global-tooltip")) node.remove();
    for (const node of clone.querySelectorAll("[data-tooltip]")) node.removeAttribute("data-tooltip");
    const limit = normalizeMatchCount(matchLimit);
    const matchEntries = [...clone.querySelectorAll(".match-list > .match-entry")];
    for (const entry of matchEntries.slice(limit)) entry.remove();
    clone.querySelector(".match-pagination")?.remove();

    const surface = document.createElement("div");
    surface.className = "overview-share-surface";
    surface.append(clone);
    const watermark = document.createElement("footer");
    watermark.className = "overview-share-watermark";
    watermark.textContent = "DEEP LEGENDS";
    surface.append(watermark);
    return surface.outerHTML;
  }

  const STATUS = Object.freeze({
    idle: ["生成分享图", "download"],
    choosing: ["选择保存位置…", "loading"],
    rendering: ["正在生成超清图片…", "loading"],
    success: ["分享图已保存", "success"],
    error: ["生成失败，请重试", "error"],
  });

  function shareIcon(kind) {
    if (kind === "loading") return '<span class="mini-loading" aria-hidden="true"></span>';
    if (kind === "success") return '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="m5 12 4 4L19 6"/></svg>';
    if (kind === "error") return '<svg viewBox="0 0 24 24" aria-hidden="true"><circle cx="12" cy="12" r="9"/><path d="M12 7v6m0 4h.01"/></svg>';
    return '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4"/><path d="m7 10 5 5 5-5M12 15V3"/></svg>';
  }

  function renderButton(rawStatus) {
    const status = STATUS[rawStatus] ? rawStatus : "idle";
    const [label, icon] = STATUS[status];
    return `<button class="overview-share-action is-${status}" type="button" data-generate-overview-share aria-live="polite"${["choosing", "rendering"].includes(status) ? " disabled" : ""}>${shareIcon(icon)}<span>${label}</span></button>`;
  }

  function setStatus(state, status) {
    state.overviewShareStatus = STATUS[status] ? status : "idle";
    const [label, icon] = STATUS[state.overviewShareStatus];
    for (const button of document.querySelectorAll("[data-generate-overview-share]")) {
      button.className = `overview-share-action is-${state.overviewShareStatus}`;
      button.disabled = ["choosing", "rendering"].includes(state.overviewShareStatus);
      button.innerHTML = `${shareIcon(icon)}<span>${label}</span>`;
    }
  }

  function resetStatus(state, delay = 0) {
    clearTimeout(state.overviewShareResetTimer);
    state.overviewShareResetTimer = setTimeout(() => setStatus(state, "idle"), delay);
  }

  async function generate(container, tab, deps) {
    const { state, privacyName, normalizeMatchCount, showToast } = deps;
    const setOverviewShareStatus = deps.setOverviewShareStatus || (status => setStatus(state, status));
    const resetOverviewShareStatus = deps.resetOverviewShareStatus || (delay => resetStatus(state, delay));
    if (["choosing", "rendering"].includes(state.overviewShareStatus)) return;
    clearTimeout(state.overviewShareResetTimer);
    const bridge = window.desktopShare;
    if (!bridge?.preparePngSave || !bridge?.captureAndSavePng) {
      setOverviewShareStatus("error");
      showToast("请在 Deep Legends 桌面客户端中生成分享图");
      resetOverviewShareStatus(2600);
      return;
    }
    setOverviewShareStatus("choosing");
    try {
      // 首次生成先选择并记住目录；之后直接分配不重名的文件路径。
      const destination = await bridge.preparePngSave(overviewShareFileName(tab, state, privacyName));
      if (destination?.canceled) {
        setOverviewShareStatus("idle");
        return;
      }
      if (destination?.directory) {
        window.dispatchEvent(new CustomEvent("deep-legends:share-directory-changed", { detail: { directory: destination.directory } }));
      }
      setOverviewShareStatus("rendering");
      const result = await bridge.captureAndSavePng({
        token: destination?.token,
        markup: createOverviewShareMarkup(container, state.settings.matchCount, normalizeMatchCount),
        theme: document.documentElement.dataset.theme || "",
        density: document.documentElement.dataset.density || "",
      });
      if (!result?.ok) throw new Error("桌面客户端未能保存分享图。");
      setOverviewShareStatus("success");
      const dimensions = result.pixelWidth && result.pixelHeight ? ` · ${result.pixelWidth} × ${result.pixelHeight}` : "";
      showToast(`分享图已保存${dimensions}`);
      resetOverviewShareStatus(3000);
    } catch (error) {
      setOverviewShareStatus("error");
      showToast(error?.message || "分享图生成失败，请重试");
      resetOverviewShareStatus(3000);
    }
  }

  window.deepLegendsOverviewShare = Object.freeze({ generate, overviewShareFileName, createOverviewShareMarkup, renderButton, setStatus, resetStatus });
  window.deepLegendsSections?.register("overview-share", () => {});
})();
