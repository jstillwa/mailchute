# Changelog

All notable changes to this project will be documented in this file.

## [1.2.0] - 2026-12-20

### Added
- Census-driven Jira Cloud & Jira Service Management (JSM) dynamic picker (`GET /integrations/jira-editor`, `partials/jira_fields.html`, `internal/integration/jira_metadata.go`, `internal/web/jira_meta_cache.go`) with `(JSM)` vs `(Jira)` space classification, paginated createmeta non-subtask Issue Types, JSM Request Types, verified Tier-1 required visible portal fields (`option` with pre-selected defaults, `textfield`, `textarea`, `date`, `number`, `array_id`), omit-aware `summary`/`description`, truncated `>200`-space targeted lookup fallback, legacy `service_desk` Jira Issue mode preservation with explicit HTML-first `Switch to JSM Request Type`, full no-JS progressive enhancement (`Load Jira options` POST `formnovalidate` + `GET /?edit=...&jira_refresh=1`), and classic JSM scope guidance (`read:servicedesk-request`, `write:servicedesk-request`) on `/integrations`.
- JSM request delivery via `POST /rest/servicedeskapi/request` with `"isAdfRequest": true`, typed-struct ADF v1 `description`/`textarea`, sanitized single-line `textfield` (`<= 255` runes), post-expansion `<= 28 KiB` payload bound, `512 KiB` response cap (`SafeHTTPClient.DoWithMaxBody` + `ErrResponseTooLarge`), `ORDER BY created DESC` retry dedup JQL search (`403`/`400`/`404`-tolerant), `3s` bounded best-effort `PUT /rest/api/3/issue/{key}` dedup label append with `10m` credential-fingerprinted capability caching and `JSMDedupPutFailures()` counter, plus offline `devmode` JSM discovery & delivery mocks (`cmd/mailchute/wire_dev.go`).

### Changed
- Raised `ir.MaxParamValueRunes` from `256` to `4096` (keeping `MaxIntegrationParams = 6`, `MaxBytes = 256 KiB`), tightened Slack/Teams/Webhook `ValidateNodeParams` to reject non-empty `Params`, inferred Jira vs JSM mode strictly from `request_type_id != ""` (zero `space_type` key, zero new persisted `jiraConfig` fields, zero SQLite migrations, standard Jira nodes byte-for-byte compatible with `v1.1.0`/`v1.1.1`), and updated `MarkDeliveryDelivered` to skip `updated_at` writes when already healthy.

### Security
- Added inbound Atlassian notification loop guard (`graph.IsAtlassianNotification` checking `X-JIRA-FingerPrint` and RFC 3834 `Auto-Submitted != "no"` + `atlassian.net`/`atlassian.com` on `From`/`Sender`/`Return-Path` without changing `DeltaSelectFingerprint()`, fail-closed in `mailrun` planner & reconciled-intent executor), strict regex + `url.PathEscape` path validation, remote pagination URL refusal, hard `422` Save & Publish blocking on unsupported/missing/stale required fields, scoped `hx-include` excluding `csrf_token` from GET URLs, per-user rate limit (`30/min`), concurrency cap (`4`), per-user cache quota (`64`/`512 KiB`), same-ms `ConfigJSON`/`SecretsCiphertext` cache key fingerprinting, `handleAdminKillSwitch` cache eviction, and `#jira-editor-*` non-HTML swap guard in `pachinko-ui.js`.

## [1.1.1] - 2026-12-20

### Fixed
- Preserved vertical viewport anchor (`<= 4px` drift) and `#board.scrollLeft` across card selection/collapse, `+ Add step`, `+ Insert step`, `Save`, `Delete`, `422` validation errors, mid-request user scrolling, and `ResizeObserver` reflows using HTMX 4.0.2 `outerMorph`, `hx-sync="#board-fragment:replace"`, `htmx:before:swap` capture, non-collapsing `syncBoardFit()`, morphed form-control reconciliation, symmetrical Chute/Assistant `<details>` retention, and `:modal` dialog upgrades.
- Isolated Rule Assistant focus strictly to `#assistant-panel` swaps, added `{ preventScroll: true }` to all `.focus()` calls, preserved `.peg-toggle` keyboard focus and `aria-expanded`, preserved `EditID` on node-scoped POST error/conflict renders, and added an automated 13-scenario headless Chrome E2E scroll test suite (`tests/e2e/board_scroll_test.mjs`).

### Security
- Updated `requireSession`, `withSecurityAndRecovery`, and `/gal/search` to emit `204 No Content` + `HX-Redirect: /login` + `Cache-Control: private, no-store` on expired/missing HTMX sessions (preventing `/login` HTML or plain-text `401` from swapping into partials), added RBAC revocation cookie clearing + `HX-Redirect` on HTMX requests, and added a client-side `htmx:before:swap` guard blocking non-HTML/missing-`#board-fragment` error swaps.

## [1.1.0] - 2026-12-20

### Added
- Parallel **`And` ("Do all")** workflow node (`internal/ir`, `internal/engine`, `web/templates/partials/tree.html`, `web/static/js/pachinko-ui.js`) supporting 2–4 parallel lanes with single-placement enforcement, no nesting, bounded cost accounting (`depth <= 12`, `deciders <= 3`, `integrations <= 4`), multi-lane Pachinko trace highlighting, and `.peg-token` deduplication.
- User-owned **Integrations** layer (`internal/integration/`, `internal/web/handlers_integrations.go`, `web/templates/integrations.html`) behind a 6-method compile-time `Provider` registry with 4 built-in providers: **Generic HTTPS Webhook** (Standard Webhooks v1 HMAC `whsec_` or Bearer), **Slack Workflow Builder webhook**, **Microsoft Teams Workflows Adaptive Card v1.4 webhook**, and **Jira Cloud REST v3** ticket creation (scoped/classic auto-detect, ADF v1, `createmeta` label caching, and JQL retry deduplication).
- AES-256-GCM connection and delivery payload encryption (`INTEGRATION_ENCRYPTION_KEY`) with origin-bound `ConnAAD` and `DeliveryAAD`, SSRF-hardened `SafeHTTPClient` (`ControlContext`, `Unmap()`, RFC 6890/8190/NetBird/deprecated IPv6 prefix blocking, redirect refusal, 64 KiB body cap, scrubbed static errors), and fresh-credential enforcement on destination/auth changes.
- Expand-only SQLite migration v5 (`integration_connections`, `integration_deliveries`, composite same-user foreign keys), transactional outbox in `CompleteIntentWithDecision`, lease-fenced 4-worker `Dispatcher` with per-user hourly quota reservation, circuit breakers, 24-hour payload scrubbing, 14-day pruning, and lease-coordinated shutdown within Kamal's 20-second drain window.
- Lazy post-move `MoveResult.WebLink` and `GetWebLink` retrieval (leaving `DeltaSelectFields` and `DeltaSelectFingerprint()` unchanged), Activity Log delivery status badges with Go-validated `https://` links, hardened TSV formula sanitization, numeric-only Admin delivery counters, and atomic Admin kill-switch pausing of both sorting and active connections.

### Security
- Widened global authentication, CSRF, and body-size middleware to all non-safe HTTP methods (`PUT`, `PATCH`, `DELETE`, `POST`), kept `/integrations*` routes strictly off `hooksHost`, and added session-HMAC-signed authenticated redirect banners and allowlisted `/login` errors.
- Scrubbed integration templates/params from Bifrost coach prompts, blocked assistant-proposed integration nodes, prevented `CreateFolder` mutations in Shadow Mode, and enforced `users.enabled_at` advancement when toggling Practice Mode to Live Mode.

## [1.0.0] - 2026-12-17

### Added
- Visual Pachinko branching email-sorting designer with inline rule, AI (**Pick One**, **Yes / No**, **Urgency Scale**), and action editors.
- Interactive rehearsal chute with path-coverage sample email generation, step-by-step drop trace, destination bin highlighting, and full-email trigger highlighting.
- Plain-English **Rule Assistant** drawer and **Make this better** wording coach backed by cached Microsoft Entra GAL context (`User.Read.All`, `Group.Read.All`, `GroupMember.Read.All`).
- Durable background Microsoft 365 runner with lease exclusivity, Exchange RBAC canary gating, practice mode, 14-day Activity Log with pagination and TSV export, and conflict-aware bulk undo.
- Vendor-neutral `ORG_NAME`, `LLM_BASE_URL`, and `LLM_API_KEY` configuration with `BIFROST_*` fallback compatibility.
- Multi-stage non-root Docker image (`deploy/Dockerfile`), CI workflow, and GHCR release workflow.
