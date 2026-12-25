"use strict";
const fs = require("node:fs");
const path = require("node:path");
const crypto = require("node:crypto");

const INTEGRITY_ERROR = "软件文件校验失败，请重新安装官方版本";
// R341 P1-3：采用固定 256 KiB 流式分块计算 SHA-256，避免主进程一次性读入 35 MB 二进制造成内存峰值尖峰。
const HASH_CHUNK_BYTES = 256 * 1024;
const MAX_PREWARM_CACHE_ENTRIES = 8;

const prewarmCache = new Map();
const inFlightPrewarms = new Map();

function rememberPrewarm(resolvedPath, entry) {
  if (prewarmCache.has(resolvedPath)) prewarmCache.delete(resolvedPath);
  prewarmCache.set(resolvedPath, entry);
  while (prewarmCache.size > MAX_PREWARM_CACHE_ENTRIES) {
    prewarmCache.delete(prewarmCache.keys().next().value);
  }
}

function sameFileFingerprint(left, right) {
  return left.size === right.size && left.mtimeNs === right.mtimeNs && left.ctimeNs === right.ctimeNs;
}

function backendHash(file) {
  if (!fs.lstatSync(file).isFile()) throw new Error(INTEGRITY_ERROR);
  const fd = fs.openSync(file, "r"), hash = crypto.createHash("sha256"), chunk = Buffer.alloc(HASH_CHUNK_BYTES);
  try {
    let count;
    while ((count = fs.readSync(fd, chunk, 0, chunk.length, null)) > 0) {
      hash.update(chunk.subarray(0, count));
    }
  } finally {
    fs.closeSync(fd);
  }
  return hash.digest("hex");
}

// R341 P1-3：在启动页展示阶段用异步可读流预热后端二进制摘要，记录 (size, mtimeNs, ctimeNs, digest)；
// 读取前后两次核对文件指纹，防止流式读取期间发生文件替换。
function prewarmBackendHash(file) {
  if (typeof file !== "string" || !file) return Promise.resolve(null);
  const resolved = path.resolve(file);
  if (inFlightPrewarms.has(resolved)) return inFlightPrewarms.get(resolved);
  const task = (async () => {
    try {
      const before = await fs.promises.lstat(resolved, { bigint: true });
      if (!before.isFile()) return null;
      const digest = await new Promise((resolve, reject) => {
        const hash = crypto.createHash("sha256");
        const stream = fs.createReadStream(resolved, { highWaterMark: HASH_CHUNK_BYTES });
        stream.on("data", chunk => hash.update(chunk));
        stream.on("error", reject);
        stream.on("end", () => resolve(hash.digest("hex")));
      });
      const after = await fs.promises.lstat(resolved, { bigint: true });
      if (!after.isFile() || !sameFileFingerprint(before, after)) return null;
      const entry = { size: after.size, mtimeNs: after.mtimeNs, ctimeNs: after.ctimeNs, digest };
      rememberPrewarm(resolved, entry);
      return entry;
    } catch (_) {
      return null;
    } finally {
      if (inFlightPrewarms.get(resolved) === task) inFlightPrewarms.delete(resolved);
    }
  })();
  inFlightPrewarms.set(resolved, task);
  return task;
}

function verifyBackend(file, expected) {
  if (!/^[a-f0-9]{64}$/.test(expected || "")) throw new Error(INTEGRITY_ERROR);
  const stat = fs.lstatSync(file, { bigint: true });
  if (!stat.isFile()) throw new Error(INTEGRITY_ERROR);
  const resolved = path.resolve(file);
  const cached = prewarmCache.get(resolved);
  let actual;
  if (cached && sameFileFingerprint(cached, stat)) {
    actual = cached.digest;
  } else {
    if (cached) prewarmCache.delete(resolved);
    actual = backendHash(file);
  }
  if (actual !== expected) throw new Error(INTEGRITY_ERROR);
  return true;
}

module.exports = { backendHash, prewarmBackendHash, verifyBackend };
