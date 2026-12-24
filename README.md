# easy-agent-playwright-res

Browser-automation **resource service** for easy-agent (ARP v1 over NATS), the successor of
`easyagent-playwright-ext`. It drives headless Chromium via Playwright (`playwright-core`),
one browser context per Agent session (per-resource binding, no shared state across Agents),
and takes screenshots/PDFs through the public **file service** (`file:<code>`).

## Shape

- Resource type `browser`, `stateful: true`. Resource id `browser/<session>` (per-Agent
  binding); the provider keeps a map `resource_id → {context}` and does **not** know agent
  identities. Roles: `developer` (drive the browser), `maintainer` (same + close all),
  `watcher` (read-only: snapshot/console/network/storage-state).
- A Node sidecar (`resources/playwright/sidecar/sidecar.mjs`, `playwright-core` +
  Chrome headless shell) owns the browser: contexts, pages, accessibility snapshot,
  locator engine, screenshot/PDF capture. The Go service speaks HTTP to it, so Go never
  reimplements Playwright.
- `create_context` opens an isolated BrowserContext; returns its `context_id` (= the
  resource's browser session id). Idle contexts are reaped (`-idle-timeout`, default 10m),
  `close_context` releases one (or `all`).
- Tools (Go methods): `create_context`, `close_context`, `navigate`, `navigate_back`,
  `snapshot`, `find`, `wait_for`, `resize`, `tabs`, `click`, `type`, `hover`,
  `select_option`, `press_key`, `drag`, `fill_form`, `handle_dialog`, `evaluate`,
  `run_code`, `console_messages`, `network_requests`, `network_request`,
  `take_screenshot` (returns `file_code`), `pdf_save` (returns `file_code`),
  `file_upload`, `drop`, `storage_state`, `set_storage_state`.
- Targets accept a snapshot `ref` (e.g. `e12`) or a Playwright selector.
- No webhooks, no NATS beyond ARP invokes; the resource pushes no events in v1.

## Run (dev)

```sh
# sidecar (Node)
cd resources/playwright/sidecar && npm install && PLAYWRIGHT_BROWSERS_PATH=/root/.cache/ms-playwright node sidecar.mjs 9222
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
`run_code` replaces `browser-run-code-unsafe` (embedding Playwright JS against `page`).
