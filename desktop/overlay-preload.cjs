"use strict";

// R325 T12：海斗叠加窗极简 preload 脚本（运行于 contextIsolation + sandbox 环境）。
// 仅暴露单向只读订阅 window.mayhemOverlay.onUpdate(cb)，不提供向主进程写回或反向调用的 IPC 能力。

const { contextBridge, ipcRenderer } = require("electron");

const OVERLAY_UPDATE_CHANNEL = "mayhem-overlay-update";

let has_latest_payload = false;
let latest_payload = null;
let latest_seq = 0;
const update_listeners = new Set();

ipcRenderer.on(OVERLAY_UPDATE_CHANNEL, (_event, payload) => {
  has_latest_payload = true;
  latest_payload = payload;
  latest_seq += 1;
  // 复制快照迭代，避免回调内部取消订阅影响遍历顺序。
  for (const listener of [...update_listeners]) {
    listener(payload);
  }
});

const overlay_bridge = Object.freeze({
  onUpdate(callback) {
    if (typeof callback !== "function") return () => {};
    let active = true;
    update_listeners.add(callback);
    // 若页面脚本注册晚于主进程首帧推送，微任务回放最新一帧；
    // 通过递增版本号校验，若微任务执行前已同步到达更新的 IPC 帧则跳过过期快照，防止旧帧覆盖新帧。
    if (has_latest_payload) {
      const snapshot = latest_payload;
      const snapshot_seq = latest_seq;
      queueMicrotask(() => {
        if (active && update_listeners.has(callback) && latest_seq === snapshot_seq) {
          callback(snapshot);
        }
      });
    }
    return () => {
      active = false;
      update_listeners.delete(callback);
    };
  },
});

contextBridge.exposeInMainWorld("mayhemOverlay", overlay_bridge);
