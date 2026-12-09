"use strict";

// R325 T12：海斗叠加窗极简 preload 脚本（运行于 contextIsolation + sandbox 环境）。
// 仅暴露单向只读订阅 window.mayhemOverlay.onUpdate(cb)，不提供向主进程写回或反向调用的 IPC 能力。

const { contextBridge, ipcRenderer } = require("electron");

const OVERLAY_UPDATE_CHANNEL = "mayhem-overlay-update";

let has_latest_payload = false;
let latest_payload = null;
const update_listeners = new Set();

ipcRenderer.on(OVERLAY_UPDATE_CHANNEL, (_event, payload) => {
  has_latest_payload = true;
  latest_payload = payload;
  // 复制快照迭代，避免回调内部取消订阅影响遍历顺序。
  for (const listener of [...update_listeners]) {
    listener(payload);
  }
});

const overlay_bridge = Object.freeze({
  onUpdate(callback) {
    if (typeof callback !== "function") return () => {};
    update_listeners.add(callback);
    // 若页面脚本注册晚于主进程首帧推送，微任务回放最新一帧，避免首帧丢失。
    if (has_latest_payload) {
      const snapshot = latest_payload;
      queueMicrotask(() => {
        if (update_listeners.has(callback)) callback(snapshot);
      });
    }
    return () => {
      update_listeners.delete(callback);
    };
  },
});

contextBridge.exposeInMainWorld("mayhemOverlay", overlay_bridge);
