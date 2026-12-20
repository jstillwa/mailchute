# Changelog

All notable changes to this project will be documented in this file.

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
