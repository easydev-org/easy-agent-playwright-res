# easy-agent-playwright-res

Browser-automation **resource service** for easy-agent (ARP v1 over NATS), the successor of
`easyagent-playwright-ext`. It drives headless Chromium via Playwright (`playwright-core`),
one or more isolated browser contexts per resource (no shared state across Agents),
and takes screenshots/PDFs through the public **file service** (`file:<code>`).

## Shape

- Resource type `browser`, `stateful: true`. Resource id `browser/<session>` (per-Agent
  binding); the provider keeps a map `resource_id → {context}` and does **not** know agent
  identities. Roles: `developer` (drive the browser), `maintainer` (same + close all),
  `watcher` (read-only: snapshot/console/network/storage-state).
- **Multiple contexts per resource**: `create-context` creates a new isolated BrowserContext each call (returns `context_id`); a browser resource may own many contexts; `list-contexts` lists them; `close-context` takes `context_id` (or `all:true`). When the resource has exactly one context, `context_id` may be omitted; with several contexts it is required.
- A Node sidecar (`resources/playwright/sidecar/sidecar.mjs`) owns the browser through
  **WebDriver BiDi** (no CDP, no Playwright): it starts a BiDi session via chromedriver
  (`webSocketUrl: true`), creates one `browser.createUserContext` + tab per context,
  subscribes to `log.entryAdded`, `network.beforeRequestSent/responseCompleted`,
  `browsingContext.userPromptOpened`, and runs every action as BiDi commands
  (`script.evaluate`, `input.performActions`, `browsingContext.*`, `storage.*`).
  Requirements: `chromedriver` matching the installed Chrome, and a `CHROME_BIN` if Chrome
  is not on PATH (e.g. `/root/.cache/ms-playwright/chromium-1260/chrome-linux64/chrome`).
- The accessibility snapshot (`snapshot`) is computed in-page by a JS function (roles +
  accessible-ish names + interactive markers `data-ai-ref`), because BiDi has no native
  AX tree API; refs resolve by `[data-ai-ref="eN"]`, and selectors support CSS, `//xpath`,
  `text=`, `role=` (no Playwright `aria-ref`).
- `create-context` opens an isolated BrowserContext; returns its `context_id`. Idle contexts are
  reaped (`-idle-timeout`, default 10m), `close-context` releases one (or `all`).
- Tools (original Playwright extension semantics, kebab-case names, backend is WebDriver BiDi):
  - `create-context` / `close-context` / `list-contexts` — BrowserContext (BiDi user context) lifecycle
  - `navigate`, `navigate-back`, `wait-for`, `resize`, `tabs`, `handle-dialog`
  - `snapshot`, `find`, `click`, `type`, `hover`, `select-option`, `press-key`, `drag`, `fill-form`
  - `evaluate`, `run-code` — **asynchronous**: the call returns `accepted: true` + `job_id` immediately,
    the script runs in the background and its result/error arrives later as a `script-result` event
    (and can be polled with `job-result {job_id}`)
  - `console-messages`, `network-requests`, `network-request`, `storage-state`, `set-storage-state`
  - `take-screenshot` / `pdf-save` (stored in the public file service, returned as `file_code`),
    `file-upload`, `drop`
  - `watch-add` / `watch-remove` / `watch-list` — subscribe this browser resource to events
    (`console-entry`, `network-request`, `network-response`, `user-prompt-opened`,
    `navigation-started`, `loaded`, `context-closed`, `script-result`). Subscribed events are pushed
    as ARP `Event`s on the resource id (core routes them to grant holders by resource_id). The
    sidecar keeps a cursor event log (`GET /events?after=N`) that the Go service polls; the pull
    methods (`console-messages`, `network-requests`, `job-result`) still work as a fallback.
  - `context_id` selects which browser context a call targets (omitted when the resource has
    exactly one). Single role `user`: everyone granted the resource can call every method and watch.
- Everything goes over WebDriver BiDi; no CDP and no Playwright dependency in the sidecar.
- Targets accept a snapshot `ref` (e.g. `e12`) or a Playwright selector.
- Everything goes over WebDriver BiDi; no CDP and no Playwright dependency in the sidecar.
- Targets accept a snapshot `ref` (e.g. `e12`) or a Playwright selector.
- No webhooks, no NATS beyond ARP invokes; the resource pushes no events in v1.

## Run (dev)

```sh
# chromedriver (matches the Chrome build) + chrome
chromedriver --port=9515 &
# sidecar (Node, no npm deps; uses global fetch/WebSocket)
CHROME_BIN=/root/.cache/ms-playwright/chromium-1260/chrome-linux64/chrome node resources/playwright/sidecar/sidecar.mjs 9222
# service
go build -o bin/playwright-res ./cmd/playwright-res
./playwright-res -addr :8094 -nats nats://127.0.0.1:4222 -sidecar http://127.0.0.1:9222 -files-url http://127.0.0.1:8080
```

Grant a browser session to an Agent with a role:

```sh
curl -X POST :8080/v1/grants -d '{"agent_id":"a1","resource_type":"browser","resource_id":"browser/a1","role":"developer","scope":"browser:write"}'
```

## Scope vs the old extension

Implemented: the 28-tool surface of `easyagent-playwright-ext` (renamed to snake_case Go
methods; same semantics) minus the multi-session `all`/`context_id` bookkeeping — the
`context_id` is the resource binding, so per-Agent isolation is by `resource_id`.
`run_code` is the escape hatch (Playwright JS snippet against `page`/`context`); method names are unprefixed (no `browser-` prefix) because invokes are already scoped by resource_id.
