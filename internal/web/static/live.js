// Live dashboard glue for htmx: htmx polls /partial and morphs it in
// (idiomorph keeps unchanged nodes, so only new feed rows animate); this
// script keeps the connection badge, ticks timers, pauses polling while the
// tab is hidden, and preserves the open state of <details>.
(() => {
  "use strict";
  const conn = document.getElementById("conn");
  const root = document.getElementById("live-root");

  function duration(seconds) {
    const s = Math.max(0, Math.floor(seconds));
    const h = Math.floor(s / 3600), m = Math.floor((s % 3600) / 60), r = s % 60;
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

  if (window.Idiomorph && Idiomorph.defaults) {
    // The server always renders <details> closed; keep what the viewer chose.
    Idiomorph.defaults.callbacks.beforeAttributeUpdated = (attr, el) =>
      !(attr === "open" && el.tagName === "DETAILS");
  }
  if (window.htmx) {
    document.body.addEventListener("htmx:beforeRequest", (e) => { if (document.hidden) e.preventDefault(); });
    document.body.addEventListener("htmx:afterRequest", (e) => setConnected(e.detail.successful));
    document.body.addEventListener("htmx:sendError", () => setConnected(false));
    document.body.addEventListener("htmx:afterSettle", tick);
    document.addEventListener("visibilitychange", () => {
      if (!document.hidden) document.dispatchEvent(new Event("visible-again"));
    });
  }
  setConnected(true);
  tick();
  setInterval(tick, 1000);
})();
