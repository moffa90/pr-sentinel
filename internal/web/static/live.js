// Live dashboard glue for htmx. htmx polls /partial every 3s and morphs it
// in (idiomorph keeps unchanged nodes). This script:
//   - keeps the tab title and favicon in step with the page state,
//   - shows a disconnected banner and dims stale data when polls fail,
//   - pauses polling while the tab is hidden,
//   - ticks elapsed/countdown timers and review progress bars,
//   - animates only feed rows added after the first load,
//   - keeps <details> open or closed as the viewer left them,
//   - reloads the page when the daemon restarted with a different build.
(() => {
  "use strict";
  const root = document.getElementById("live-root");
  const conn = document.getElementById("conn");
  const lastOk = document.getElementById("last-ok");
  const favicon = document.getElementById("favicon");
  const FAVICON_COLORS = { bad: "#dc3c3d", warn: "#e0a000", busy: "#257de0", idle: "#0aac23", off: "#4a5a8c" };
  let failures = 0;
  let lastKind = "";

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
    for (const el of root.querySelectorAll("[data-progress-since]")) {
      const t = Date.parse(el.dataset.progressSince);
      const total = Number(el.dataset.progressTotal);
      if (Number.isNaN(t) || !(total > 0)) continue;
      const pct = Math.min(100, ((now - t) / 1000 / total) * 100);
      el.firstElementChild.style.width = `${pct.toFixed(1)}%`;
      el.classList.toggle("late", pct >= 80);
      el.setAttribute("aria-valuenow", String(Math.round(pct)));
    }
  }

  const buildMeta = document.querySelector('meta[name="pr-sentinel-build"]');
  const pageBuild = buildMeta ? buildMeta.content : "";

  function syncState() {
    const st = root.querySelector("#page-state");
    if (!st) return;
    // The daemon restarted with a newer build: this tab's styles and scripts
    // are stale, so load the page again.
    if (pageBuild && st.dataset.build && st.dataset.build !== pageBuild) {
      location.reload();
      return;
    }
    if (st.dataset.title) document.title = st.dataset.title;
    const kind = st.dataset.kind || "idle";
    if (kind !== lastKind && favicon) {
      lastKind = kind;
      const svg = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 16 16"><circle cx="8" cy="8" r="7" fill="${FAVICON_COLORS[kind] || FAVICON_COLORS.idle}"/></svg>`;
      favicon.href = `data:image/svg+xml,${encodeURIComponent(svg)}`;
    }
  }

  function setConnected(ok) {
    failures = ok ? 0 : failures + 1;
    // One missed poll can be a blip; two in a row means the daemon is gone.
    const offline = failures >= 2;
    document.body.classList.toggle("offline", offline);
    conn.textContent = offline ? "Disconnected" : "Live";
    conn.className = offline ? "conn bad" : "conn ok";
    if (ok && lastOk) lastOk.textContent = new Date().toLocaleTimeString();
    if (offline) document.title = "✕ Disconnected · pr-sentinel";
  }

  if (window.Idiomorph && Idiomorph.defaults) {
    const cb = Idiomorph.defaults.callbacks;
    // The server always renders <details> closed; keep what the viewer chose.
    cb.beforeAttributeUpdated = (attr, el) => !(attr === "open" && el.tagName === "DETAILS");
    // Animate feed rows that arrive after the first load, and only those.
    cb.afterNodeAdded = (node) => {
      if (node.nodeType === 1 && node.matches("li[id^='ev-']")) {
        node.classList.add("fresh");
        setTimeout(() => node.classList.remove("fresh"), 700);
      }
    };
  }
  if (window.htmx) {
    document.body.addEventListener("htmx:beforeRequest", (e) => { if (document.hidden) e.preventDefault(); });
    document.body.addEventListener("htmx:afterRequest", (e) => setConnected(e.detail.successful));
    document.body.addEventListener("htmx:sendError", () => setConnected(false));
    document.body.addEventListener("htmx:afterSettle", () => { syncState(); tick(); });
    document.addEventListener("visibilitychange", () => {
      if (!document.hidden) document.dispatchEvent(new Event("visible-again"));
    });
  }
  setConnected(true);
  syncState();
  tick();
  setInterval(tick, 1000);
})();

// Repository editor: forms load into a <dialog> outside the polled content,
// so refreshes never touch what is being typed.
(() => {
  "use strict";
  const dialog = document.getElementById("editor");
  const body = document.getElementById("editor-body");
  if (!dialog || !body) return;
  document.body.addEventListener("htmx:afterSwap", (e) => {
    if (e.detail.target === body && !dialog.open) dialog.showModal();
  });
  dialog.addEventListener("click", (e) => {
    if (e.target === dialog || e.target.closest("[data-close]")) dialog.close();
  });
  dialog.addEventListener("close", () => { body.replaceChildren(); });
  document.body.addEventListener("config-saved", () => {
    // Show the confirmation briefly, then close and refresh the page.
    setTimeout(() => dialog.close(), 900);
    document.dispatchEvent(new Event("visible-again"));
  });
})();
