"use strict";

const { contextBridge, ipcRenderer } = require("electron");

let mainWindowVisible=false;const visibleListeners=new Set();ipcRenderer.on('desktop-window-visible',()=>{mainWindowVisible=true;for(const callback of visibleListeners)callback();});
contextBridge.exposeInMainWorld("desktopWindow", {onResizeTrace(callback){if(typeof callback!=="function")return;const listener=(_event,value)=>callback(value);ipcRenderer.on("desktop-window-resize-trace",listener);return ()=>ipcRenderer.removeListener("desktop-window-resize-trace",listener);},onVisible(callback){if(typeof callback!=="function")return;visibleListeners.add(callback);if(mainWindowVisible)queueMicrotask(callback);return ()=>visibleListeners.delete(callback);}});

contextBridge.exposeInMainWorld("desktopClipboard", {
  copyText(text) { return ipcRenderer.invoke("desktop-copy-text", typeof text === "string" ? text.slice(0, 256) : ""); },
});

contextBridge.exposeInMainWorld("desktopScale", {
  get() { return ipcRenderer.invoke("desktop-scale-get"); },
  set(mode, value) { ipcRenderer.send("desktop-scale-set", mode, value); },
  // The renderer owns the actual zoom (CSS `zoom` on .app-frame) so the browser
  // preview scales too; the shell only mirrors the effective step so the native
  // Windows caption overlay and the minimum window size stay in step with it.
  applied(scale) { if (typeof scale === "number" && Number.isFinite(scale)) ipcRenderer.send("desktop-scale-applied", scale); },
  onChanged(callback) {
    if (typeof callback !== "function") return;
    const listener = (_event, payload) => callback(payload);
    ipcRenderer.on("desktop-scale-changed", listener);
    return () => ipcRenderer.removeListener("desktop-scale-changed", listener);
  },
});

contextBridge.exposeInMainWorld("desktopTheme", {
  setTheme(theme) {
    if (theme === "dark" || theme === "light") ipcRenderer.send("desktop-theme", theme);
  },
  setModalOpen(open) {
    ipcRenderer.send("desktop-modal", Boolean(open));
  },
  exitFullscreen() {
    ipcRenderer.send("desktop-fullscreen-exit");
  },
});

contextBridge.exposeInMainWorld("desktopShare", {
  setSaveDirectory(directory) { return ipcRenderer.invoke("desktop-share-set-directory", directory); },
  onDirectoryChanged(callback) {
    if (typeof callback !== "function") return;
    const listener = (_event, value) => callback(value);
    ipcRenderer.on("desktop-export-directory-changed", listener);
    return () => ipcRenderer.removeListener("desktop-export-directory-changed", listener);
  },
  preparePngSave(suggestedName) {
    const name = typeof suggestedName === "string" ? suggestedName.slice(0, 160) : "";
    return ipcRenderer.invoke("desktop-share-prepare-save", name);
  },
  getSaveDirectory() {
    return ipcRenderer.invoke("desktop-share-get-directory");
  },
  chooseSaveDirectory() {
    return ipcRenderer.invoke("desktop-share-choose-directory");
  },
  captureAndSavePng(payload) {
    const token = typeof payload?.token === "string" ? payload.token : "";
    const markup = typeof payload?.markup === "string" ? payload.markup : "";
    const theme = typeof payload?.theme === "string" ? payload.theme : "";
    const density = typeof payload?.density === "string" ? payload.density : "";
    if (!/^[A-Za-z0-9_-]{24,128}$/.test(token) || !markup.startsWith('<div class="overview-share-surface"') || markup.length > 8 * 1024 * 1024) {
      return Promise.reject(new Error("分享图内容无效。"));
    }
    return ipcRenderer.invoke("desktop-share-capture-and-save", { token, markup, theme, density });
  },
});


contextBridge.exposeInMainWorld("desktopDiagnostics", {
  getSaveDirectory() { return ipcRenderer.invoke("desktop-diagnostics-get-directory"); },
  chooseSaveDirectory() { return ipcRenderer.invoke("desktop-diagnostics-choose-directory"); },
  onError(callback) { if (typeof callback === "function") ipcRenderer.on("desktop-diagnostics-error", (_event, message) => callback(String(message))); },
  onCompleted(callback) {
    if (typeof callback !== "function") return;
    ipcRenderer.on("desktop-diagnostics-completed", (_event, exportID) => callback(String(exportID || "")));
  },
  openFolder(exportID) { return ipcRenderer.invoke("desktop-diagnostics-open-folder", String(exportID || "")); },
});

// Independent of the browser HTTP connection pool; expose no process or token.
const licenseEnabled = typeof process !== "undefined" && process.argv?.includes("--deep-legends-license") === true;
let pendingLicenseApply = null;
const licenseApplyListeners = new Set();
if (licenseEnabled) ipcRenderer.on("desktop-license-apply", (_event, value) => {
  pendingLicenseApply = value;
  for (const listener of licenseApplyListeners) listener(value);
});
contextBridge.exposeInMainWorld("desktopNetwork", {
  refresh() { ipcRenderer.send("desktop-proxy-refresh"); },
});

contextBridge.exposeInMainWorld("desktopBackend", {
  licenseEnabled,
  getState() { return ipcRenderer.invoke("desktop-backend-state"); },
  restart() { return ipcRenderer.invoke("desktop-backend-restart"); },
  licensed() { if (licenseEnabled) ipcRenderer.send("desktop-license-active"); },
  licenseStateChanged() { if (licenseEnabled) ipcRenderer.send("desktop-license-changed"); },
  licenseObserved() { if (licenseEnabled) ipcRenderer.send("desktop-license-observed"); },
  licenseRendered(id) { if (licenseEnabled && Number.isSafeInteger(id)) ipcRenderer.send("desktop-license-rendered", id); },
  onLicenseApply(callback) {
    if (!licenseEnabled || typeof callback !== "function") return;
    licenseApplyListeners.add(callback);
    if (pendingLicenseApply) queueMicrotask(() => callback(pendingLicenseApply));
    return () => licenseApplyListeners.delete(callback);
  },
  onStateChanged(callback) {
    if (typeof callback !== "function") return;
    const listener = (_event, state) => callback(state);
    ipcRenderer.on("desktop-backend-state", listener);
    return () => ipcRenderer.removeListener("desktop-backend-state", listener);
  },
});

contextBridge.exposeInMainWorld("desktopUpdate", {
  ready() { ipcRenderer.send("desktop-update-ready"); },
});

contextBridge.exposeInMainWorld("desktopPreferences", {
  get() { return ipcRenderer.invoke("desktop-preferences-get"); },
  update(patch) { return ipcRenderer.invoke("desktop-preferences-update", patch); },
  openDirectory(kind) { return ipcRenderer.invoke("desktop-open-directory", kind); },
  openGithub() { return ipcRenderer.invoke("desktop-open-github"); },
});
