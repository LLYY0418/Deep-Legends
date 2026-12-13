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

  async function generate(container, tab, deps) {
    const { state, privacyName, normalizeMatchCount, setOverviewShareStatus, resetOverviewShareStatus, showToast } = deps;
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

  window.deepLegendsOverviewShare = Object.freeze({ generate, overviewShareFileName, createOverviewShareMarkup });
  window.deepLegendsSections?.register("overview-share", () => {});
})();
