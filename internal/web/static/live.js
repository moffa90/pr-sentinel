// Live refresh for the pr-sentinel status page: swaps in fresh server-rendered
// content every few seconds and ticks elapsed/countdown timers every second.
(() => {
  "use strict";

  const VISIBLE_MS = 3000;  // refresh interval while the tab is visible
  const HIDDEN_MS = 30000;  // and while it's in the background
  const root = document.getElementById("live-root");
  const conn = document.getElementById("conn");
  let timer = null;
  let inFlight = false;

  function duration(seconds) {
    const s = Math.max(0, Math.floor(seconds));
    const h = Math.floor(s / 3600);
    const m = Math.floor((s % 3600) / 60);
    const r = s % 60;
    if (h > 0) return `${h}h ${String(m).padStart(2, "0")}m`;
    if (m > 0) return `${m}m ${String(r).padStart(2, "0")}s`;
    return `${r}s`;
  }

  function tick() {
    const now = Date.now();
    for (const el of root.querySelectorAll("[data-since]")) {
      const t = Date.parse(el.dataset.since);
      if (!Number.isNaN(t)) el.textContent = duration((now - t) / 1000);
    }
    for (const el of root.querySelectorAll("[data-until]")) {
      const t = Date.parse(el.dataset.until);
      if (Number.isNaN(t)) continue;
      const left = (t - now) / 1000;
      el.textContent = left > 0 ? `in ${duration(left)}` : "any moment";
    }
  }

  function setConnected(ok) {
    conn.textContent = ok ? "live" : "disconnected";
    conn.className = ok ? "pill ok" : "pill bad";
  }

  function schedule(ms) {
    clearTimeout(timer);
    timer = setTimeout(refresh, ms);
  }

  async function refresh() {
    if (inFlight) return;
    inFlight = true;
    try {
      const res = await fetch("/partial", { cache: "no-store", headers: { Accept: "text/html" } });
      if (!res.ok) throw new Error(`HTTP ${res.status}`);
      const html = await res.text();
      // Keep the feed's scroll position across swaps.
      const feed = root.querySelector(".feed");
      const scroll = feed ? feed.scrollTop : 0;
      root.innerHTML = html;
      const next = root.querySelector(".feed");
      if (next) next.scrollTop = scroll;
      setConnected(true);
      tick();
    } catch (_) {
      setConnected(false);
    } finally {
      inFlight = false;
      schedule(document.hidden ? HIDDEN_MS : VISIBLE_MS);
    }
  }

  document.addEventListener("visibilitychange", () => {
    if (!document.hidden) refresh();
  });

  setConnected(true);
  tick();
  setInterval(tick, 1000);
  schedule(VISIBLE_MS);
})();
