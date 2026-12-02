"use strict";

function proxyURLFromResolution(value) {
  for (const raw of String(value || "").split(";")) {
    const directive = raw.trim();
    if (/^DIRECT$/i.test(directive)) return "";
    const match = /^(PROXY|HTTPS|SOCKS5|SOCKS)\s+([^\s]+)$/i.exec(directive);
    if (!match) continue;
    const scheme = match[1].toUpperCase() === "HTTPS" ? "https" : match[1].toUpperCase().startsWith("SOCKS") ? "socks5" : "http";
    try {
      const parsed = new URL(`${scheme}://${match[2]}`);
      if (!parsed.hostname || parsed.username || parsed.password || (parsed.pathname && parsed.pathname !== "/")) continue;
      return parsed.toString().replace(/\/$/, "");
    } catch (_) {}
  }
  return "";
}

async function resolveSystemProxy(defaultSession, target, timeoutMs = 2500, fallback = "") {
  if (!defaultSession?.resolveProxy) return fallback;
  let timer;
  try {
    const result = await Promise.race([
      defaultSession.resolveProxy(target),
      new Promise((resolve) => { timer = setTimeout(() => resolve(null), timeoutMs); }),
    ]);
    return result === null ? fallback : proxyURLFromResolution(result);
  } catch (_) {
    return fallback;
  } finally {
    clearTimeout(timer);
  }
}

function createProxyRefreshPolicy(readInterfaces, now = Date.now) {
  const fallbackMs = 5 * 60_000;
  let previous, lastRefresh = -Infinity;
  return {
    due(force) {
      let addresses;
      try {
        addresses = JSON.stringify(Object.entries(readInterfaces()).flatMap(([name, rows]) =>
          (rows || []).filter(row => !row.internal).map(row => [name, row.family, row.address])
        ).sort());
      } catch {
        addresses = previous;
      }
      const time = now();
      if (!force && addresses === previous && time - lastRefresh < fallbackMs) return false;
      previous = addresses;
      lastRefresh = time;
      return true;
    },
    retry() { lastRefresh = -Infinity; },
  };
}

module.exports = { proxyURLFromResolution, resolveSystemProxy, createProxyRefreshPolicy };
