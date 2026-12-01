# Vendored scripts

Embedded into the binary and served from `/static/`, so the dashboard loads nothing from a CDN.

| File | Package | Source | SHA-256 |
|---|---|---|---|
| `htmx.min.js` | htmx.org 2.0.4 | https://unpkg.com/htmx.org@2.0.4/dist/htmx.min.js | `e209dda5c8235479f3166defc7750e1dbcd5a5c1808b7792fc2e6733768fb447` |
| `idiomorph-ext.min.js` | idiomorph 0.7.3 | https://unpkg.com/idiomorph@0.7.3/dist/idiomorph-ext.min.js | `1589f425608653a841fa06ef2bb103a59e19f1e6d27064cff894d365efd6d948` |

To upgrade, download the new versions, update this table, and check the dashboard still loads under its CSP (`script-src 'self'`; htmx is configured with `allowEval: false`).
