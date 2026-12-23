# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [1.7.1] - 2026-12-23

### Fixed

- **Fair database write queue**: every SQLite write in `internal/db` now waits in one first-come, first-served queue (`acquireWriter`). SQLite's busy handler let a frequent writer, such as the integration claim loop, lock out other writers until `SQLITE_BUSY`. A sent Slack, Teams, or webhook delivery could then miss its "delivered" update and be sent again.
- **One-time webhook secret test**: `TestIntegrationsCreateAllProvidersOneTimeSecretAndCanarySafety` decodes HTML before it looks for the secret, so secrets that contain `+` no longer fail it at random.

## [1.7.0] - 2026-12-23

### Added

- **Help guide cartoon**: added "The cake incident", a captioned two-and-a-half-minute cartoon on `/help` that explains rules, AI cards, Practice mode, soft delete, and Undo. It runs from `web/static/js/help-film.js` under the existing Content Security Policy and reads its captions from the server-rendered transcript, which stays readable without JavaScript.

## [1.5.1] - 2026-12-21

### Added

- **Browser E2E CI job**: added an `e2e` job to `.github/workflows/ci.yml` (reusing 40-character SHA-pinned actions with `persist-credentials: false`) that verifies `google-chrome`, pre-warms the `-tags devmode` build cache in a trap-cleaned temporary directory, and runs the 16-scenario headless Chrome suite (`tests/e2e/board_scroll_test.mjs`).
- **Structured HTTP access logging**: wrapped both `uiHandler` and `hooksHandler` with `withAccessLog` (`slog.Info` `"http request"` with `surface`, `method`, path-only `path`, `status`, and `duration_ms`), emitting `/health` and `/readyz` probes at `Debug` only.
- **Complete Help guide card coverage**: updated `web/templates/help.html` to document all five board card types (`Rule Check`, `AI Step`, `Action`, `Do All (AND)`, and `Integration`).

### Changed

- **Resumable Graph delta sync for large mailboxes**: updated `internal/graph.DeltaInbox` to combine `Prefer: IdType="ImmutableId", odata.maxpagesize=200` and return bounded resumable `@odata.nextLink` chunks (50 pages per chunk) instead of failing at the 200-page ceiling; updated `internal/mailrun.Runner.sweepUser` to persist intermediate `NextLink` cursors in `folder_deltas`, loop monotonically with stuck-link detection, and skip pre-`EnabledAt`, draft, read, flagged, and already-processed historical mail in O(1) before per-message Graph, AI, or SQLite calls.
- **Choice decider prompt precedence**: updated `internal/decider` (`typesafe.go` and `google.go`) so choice-mode prompts prefer the node's explicit `Question` text before falling back to `Title`.
- **Sample deck coverage and offline coach ergonomics**: updated `BifrostCoach.GenerateSampleDeck` to check generated samples against reachable workflow outcomes and retry once with missing-branch feedback; replaced placeholder instructions in offline `DevCoach` with concrete examples, preserved earlier `from`/`domain` sender constraints across scale and choice sample generation, and resolved 2-letter department quick replies (`IT`, `HR`, `QA`) without false-matching lowercase `"it"`.
- **Injected logger for Jira integration provider**: added `Logger` to `internal/integration.DefaultRegistryConfig` and `NewJiraProviderWithLogger` (wired through `cmd/mailchute/wire_prod.go` and `wire_dev.go`), replacing direct package-level `slog.Warn` calls in `jira.go`.

### Fixed

- **Conflict-safe Graph category updates and certificate gap detection**: parsed `@odata.etag` on `MessageSummary` and sent `If-Match` on `PatchMessage` with bounded retries (up to 3) on HTTP 412 Precondition Failed by re-reading and re-merging live categories; updated `internal/graph` certificate checks (`CertExpiryDays`, `CertExpiryAlert`, `CertAlertGap`, `CertValidityGap`) to flag validity gaps where `next.NotBefore > current.NotAfter`; cleared stale removal records in `mock_dev.go` when a message returns to Inbox and asserted concurrent lifecycle errors in `mock_dev_test.go`.
- **Cloud-only user identity binding and OIDC negative tests**: stopped storing `entra_oid` into `ad_immutable_id` for cloud-only users (using a zero-migration internal `cloud:` sentinel mapped back to `""` in `internal/db/repo_users.go`) and added `UserRepo.BindADImmutableID` for one-time unbound-to-real binding while rejecting mismatches with `403`; added explicit negative tests for OIDC state mismatch and ID-token nonce mismatch (`internal/auth/auth_test.go`).
- **Board concurrency, Assistant staleness and history, Testbench trace freshness, and Activity warnings**: preserved submitted `draft_revision` across `jira_refresh` and validation re-renders so stale saves trigger `409` conflicts; mapped `ir.ErrBranchOccupied` on action updates to the `placement` field with plain-English copy; bound `POST /assistant/apply` to a deterministic SHA-256 `proposal_id` rejecting stale-tab applies with `409` while persisting clarifying questions and concise proposal summaries in assistant history; stored `draft_revision` and `ir_digest` in `storedDropTrace` so step mode re-evaluates after draft edits; logged Activity delivery-status query failures and surfaced a non-fatal warning banner on `activity.html`.
- **Build-info and periodic scrub test fidelity**: extracted injectable `resolveBuildInfoWith` in `cmd/mailchute/main.go` so `version_test.go` exercises real `vcs.time` parsing, and eliminated the poll-vs-defer race in `TestDispatcherPeriodicScrubExpiredDeliveryPayloads` so periodic ticker scrubbing is proven after startup scrub completion.

## [1.5.0] - 2026-12-20

### Added

- **Pachinko Pegboard brand mark**: added `web/static/favicon.svg`, inline 22x22 `.brand-mark` SVG in the top bar (preserving the `#brand-version-tip` hover/focus tooltip), and 48x48 `.login-mark` SVG hero lockup on `/login`.
- **Canary halt visibility and alerting**: exposed `Runner.CanaryHalted()` in `/admin` (showing `Halted (RBAC canary)` with a warning banner and danger badge), wired `OnCanaryHalt` to `SLACK_WEBHOOK_URL` notifications in production, and added structured `slog.Warn` audit logs for per-user and global kill-switch actions.
- **Documentation and high-DPI screenshots**: refreshed all product screenshots in `docs/images/*.png` at 2x HiDPI (`1440x900` logical viewport), added `login.png` and `rule-editor.png`, documented `INTEGRATION_ENCRYPTION_KEY` and integration environment variables in `README.md`, and updated `docs/USER-GUIDE.md` with complete UI route tables and v1.2–v1.5 board features.

### Changed

- **CI supply-chain hardening**: pinned every GitHub Action in `.github/workflows/ci.yml` and `.github/workflows/publish-image.yml` to full 40-character commit SHAs, set `persist-credentials: false` on checkout steps, and added a `concurrency` group to `publish-image.yml` so overlapping publishes serialize per ref.
- **Deployment and backup hardening**: added `INTEGRATION_ENCRYPTION_KEY` to `config/deploy.example.yml`, aligned `proxy.healthcheck.path` to `/readyz`, documented split-ingress proxy separation, and updated `deploy/backup-sqlite.sh` with `flock` serialization, PID-scoped temporary files, non-clobbering same-second snapshots, and strict positive-integer validation rejecting all-zero values (`00`, `000`).
- **Rule Assistant and Coach bounds**: generated Rule Assistant rule-field instructions from `ir.RuleFields` with validator bounds, bounded GAL and conversation prompt sizes and persisted history length, avoided `/v1/v1/chat/completions` duplication when `LLM_BASE_URL` ends with `/v1`, and supported offline wording improvements for scales with any valid level count (2–10).

### Fixed

- **Graceful shutdown and default logging**: decoupled HTTP `BaseContext` from signal-canceled `rootCtx` so in-flight requests drain before cancellation during `SIGTERM`, and registered the JSON logger with `slog.SetDefault`.
- **Auth, OIDC, and config validation**: updated returning dev-mode users' display names and admin flags on `/dev/login`, verified the OIDC `state` cookie before clearing it so stale tabs cannot wipe newer pending logins, failed OIDC callbacks when `UserInfo` fails after missing ID-token groups instead of clearing admin status, propagated `DeleteSession` errors in session rotation and logout, and rejected hostless port URLs (such as `https://:8080`).
- **Jira/JSM metadata and integration dispatcher**: scoped Jira `labels_supported` caching per `(credentials, projectKey, issueType)` without persisting transient probe errors as `false`, prevented duplicate retries when JSM `201 Created` response parsing fails, ensured per-user quota deferrals do not stall available dispatcher workers, stopped status-write retries from double-counting circuit-breaker failures, and logged storage and decrypt errors cleanly.
- **Runner, Graph, Decider, Engine, and web handlers**: hardened deferred replay expiry and move-recovery checks (verifying message identity/parent, intervening human read/flag edits, circuit breakers, and persisting refreshed move destination IDs), closed permanent Graph 4xx intents, scoped startup subscription orphan deletion to this deployment's `NotificationURL`, preferred working rotated certificates, logged and skipped individual failing GAL groups, fixed unclosed `<head>` HTML stripping, guarded `Retry-After` overflow and HTTP status precedence in deciders, validated TypeSafe scale answers and all-zero distributions, fixed overlapping highlight span merges and `preview_contains` field-boundary bridging, and fixed concurrent draft creation races, template-load coach state handling, handler error logging/status codes, and panic stack logging.

### Security

- **Dedicated `CSRF_SECRET` support**: implemented optional `CSRF_SECRET` (minimum 32 bytes when set) in `internal/config` and `internal/auth.SessionManager`, falling back to a domain-separated key derived from `SESSION_SECRET` when unset.
- **SSRF IPv4-mapped IPv6 validation**: rejected IPv4-mapped IPv6 addresses consistently in `internal/integration.SafeHTTPClient` (`ValidateAddress`).
- **Exchange RBAC scope documentation**: updated `docs/USER-GUIDE.md` so `New-ManagementScope` restricts access via opt-in `MemberOfGroup` rather than `*@example.com`, and documented verifying an opted-out employee stays out of scope.

## [1.4.0] - 2026-12-20

### Added

- Dynamic Rule Check and Action card editors showing only the controls matching the selected rule field or mailbox placement, including non-JS progressive enhancement (`web/templates/partials/tree.html`, `web/static/js/pachinko-ui.js`, `internal/web/templates.go`).
- `continue_next` option on Integration cards so workflows can send an external notification or ticket and keep sorting down the tree (`internal/ir/`, `internal/engine/eval.go`, `internal/web/`).

## [1.3.0] - 2026-12-20

### Changed

- Renamed session and OIDC cookies from `mailsorter` to `mailchute` (`internal/auth/`).

## [1.2.1] - 2026-12-20

### Added

- Collapsible **Safety notices on your sorting tree** banner with readable clickable step links that jump straight to each referenced card editor (`web/templates/board.html`, `internal/ir/validate.go`, `internal/web/templates.go`).
- Hover and focus version and release-date tooltip (`#brand-version-tip`) on the top-bar brand link populated from build-time `ldflags` (`cmd/mailchute/main.go`, `web/templates/base.html`).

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

[Unreleased]: https://github.com/jstillwa/mailchute/compare/v1.5.1...HEAD
[1.5.1]: https://github.com/jstillwa/mailchute/compare/v1.5.0...v1.5.1
[1.5.0]: https://github.com/jstillwa/mailchute/compare/v1.4.0...v1.5.0
[1.4.0]: https://github.com/jstillwa/mailchute/compare/v1.3.0...v1.4.0
[1.3.0]: https://github.com/jstillwa/mailchute/compare/v1.2.1...v1.3.0
[1.2.1]: https://github.com/jstillwa/mailchute/compare/v1.2.0...v1.2.1
[1.2.0]: https://github.com/jstillwa/mailchute/compare/v1.1.1...v1.2.0
[1.1.1]: https://github.com/jstillwa/mailchute/compare/v1.1.0...v1.1.1
[1.1.0]: https://github.com/jstillwa/mailchute/compare/v1.0.0...v1.1.0
[1.0.0]: https://github.com/jstillwa/mailchute/releases/tag/v1.0.0
