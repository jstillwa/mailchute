# Mailchute

Mailchute sorts Microsoft 365 email through a visual branching tree. It runs as one Go binary with SQLite WAL, server-rendered HTML, and htmx 4.

Every new email enters at the top of a user's tree. The email moves down through rule cards, AI cards, and actions until it reaches a destination bin.

## Capabilities

- **Branching Sorting Tree**: Build top-to-bottom trees with exact rules and AI steps. Match a sender, team, domain, subject word, file, RSVP, or thread. Add **AI Pick One**, **AI Yes / No**, and **AI Urgency Scale** cards when exact rules are not enough.
- **Fit-to-Width Canvas**: View wide trees with no side scrolling. Mailchute scales the tree to fit the board width and offers a **Fit to width** / **Zoom: 100%** button.
- **Safe Rehearsal Chute**: Open the **Incoming email chute** to build sample emails for each branch. Drop one email, step card by card, or drop the whole deck. Click **Read** to view the full email and see which card matched.
- **Rule Assistant**: Open the **Rule Assistant** side panel and type a rule in plain words. The Assistant reads the cached Entra staff list (`User.Read.All`, `Group.Read.All`, `GroupMember.Read.All`) to find people, teams, titles, and countries. Review each proposed card before applying it to your draft.
- **Prompt Coach (`Make this better`)**: Open any AI card and click **Make this better**. Compare the old and new wording before you save.
- **Practice Mode and 14-Day Bulk Undo**: New users start in **Practice mode**. Practice mode logs decisions without moving mail in Outlook. You can undo live moves for 14 days in the **Activity Log**. Bulk Undo restores only fields Mailchute changed and pauses sorting at once.
- **Soft Delete Only**: Delete actions move mail to `Deleted Items` through Graph `/move`. Mailchute never sends HTTP `DELETE`, and checks block custom folders under `Deleted Items`.
- **Exchange RBAC and Canary Probes**: The Entra app holds zero `Mail.*` roles. Mailbox access comes only from an Exchange Online RBAC policy scoped to opted-in mailboxes. Mailchute checks two out-of-scope canary mailboxes at start and every hour. If either canary fails to return `403`, Mailchute halts all sorting and recovery.
- **Split-Ingress Webhooks and Delta Sync**: Public Graph webhooks (`/webhooks/graph`, `/webhooks/graph/lifecycle`, `/readyz`) bind to one public host. The UI, Activity Log, Admin view, and OIDC callback stay on an internal host. A 2-minute delta sync catches any missed webhook event.

## Screenshots

### Branching Sorting Board

![Mailchute sorting board with branching tree, closed chute, and bins.](docs/images/board.png)

*The board opens with the chute closed so the full tree stays in view. Click any card to open its inline editor.*

### Incoming Email Chute and Drop Trace

![Incoming email chute open with test emails, trace steps, and lit path.](docs/images/drop-trace.png)

*Drop test emails to light up the winning path card by card. The trace shows each step on the right and updates the bin counts at the bottom.*

### Full-Email Inspector Dialog

![Full-email dialog with headers, body text, and matched cards.](docs/images/inspector-dialog.png)

*Click Read on any test email to open the full text and see each card that fired along the path.*

### Rule Assistant

![Rule Assistant side panel beside the auto-fitted tree.](docs/images/assistant.png)

*The Assistant reads your staff list and asks short questions with quick-reply buttons. The tree fits beside the panel with no side scrolling.*

### Inline Wording Coach (`Make this better`)

![AI card editor with old and new wording from the Coach.](docs/images/card-coach.png)

*Click Make this better inside any AI card to view an old-and-new wording diff tied to your draft.*

### Activity Log and Bulk Undo

![Activity Log table with live rows, practice rows, and Undo boxes.](docs/images/activity.png)

*The Activity Log keeps 14 days of results. Search, sort, page through 25, 50, or 100 rows, export TSV, or undo live moves.*

### Operations and Admin Console

![Admin view with user counts, system health, and pause buttons.](docs/images/admin.png)

*The Admin view shows counts, AI token totals, RBAC status, and pause buttons. Email subjects, senders, and bodies never appear here.*

See the [User and Operator Guide](docs/USER-GUIDE.md) for card types, Exchange RBAC setup, OIDC group claims, and deploy steps.

## Architecture

```text
+-------------------------------------------------------------------+
| Internal Network / VPN                                            |
|                                                                   |
|  Browser (HTML-first + htmx 4, strict CSP)                        |
|      |  HTTPS (BASE_URL: /, /activity, /admin, /help, /auth/*)    |
|      v                                                            |
|  +-------------------------------------------------------------+  |
|  | Mailchute Go Binary (cmd/mailchute, single container)       |  |
|  |                                                             |  |
|  |  Web UI & OIDC PKCE       SQLite WAL (/data/mailchute.db)   |  |
|  |  Workflow IR & Engine     Durable Execution Intents         |  |
|  |  Hourly GAL Cache         14-Day Activity & Undo Ledger     |  |
|  +--------+---------------------+--------------------+---------+  |
+-----------|---------------------|--------------------|------------+
            |                     |                    |
   HTTPS    |            HTTPS    |           HTTPS    |
            v                     v                    v
   Microsoft Graph        Decider API          OpenAI-Compatible LLM
   (Cert Auth +           (Google Gemini       (Rule Assistant,
    Exchange RBAC +        Decisions or         Wording Coach,
    2 Canary Probes)       TypeSafe Jev)        Test Email Deck)
            ^
            |  HTTPS POST (HOOKS_BASE_URL: /webhooks/graph*)
   Microsoft Graph Webhooks (public reverse proxy, UI routes return 404)
```

## Quickstart (Local Dev Mode)

Run Mailchute offline with mock mailboxes, a mock staff list, and a local decider.

```bash
ENV=development \
DEV_MODE=1 \
BASE_URL=http://localhost:8080 \
DB_PATH=/tmp/mailchute-dev.db \
SESSION_SECRET=dev-session-secret-must-be-at-least-32-bytes \
go run -tags devmode ./cmd/mailchute
```

Open `http://localhost:8080` and sign in with the dev user picker.

Release builds omit `-tags devmode`. Those builds compile out `/dev/*` routes and fail to start if you set `DEV_MODE=1`.

## Container Deployment (GHCR)

Pull the release image from GitHub Container Registry.

```bash
docker pull ghcr.io/jstillwa/mailchute:latest
```

Build the image from source.

```bash
docker build -f deploy/Dockerfile -t mailchute:local .
```

Copy `config/deploy.example.yml` and `.kamal/secrets.example` to deploy with Kamal 2. Mount `/data` writable by UID `1000` for SQLite WAL. Mount `/secrets` read-only for the Graph PEM cert.

## Configuration Reference

| Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `ENV` | Yes | none | Set `production` or `development`. |
| `DEV_MODE` | No | unset | Set `1` in `-tags devmode` builds for local mock auth and decider. |
| `LISTEN_ADDR` | No | `:8080` | HTTP listen address inside the container. |
| `BASE_URL` | Yes | none | HTTPS origin for the web UI host. |
| `HOOKS_BASE_URL` | No | none | Separate HTTPS origin for public Graph webhooks. |
| `DB_PATH` | Yes | none | SQLite database file path (mode `0600`, WAL mode). |
| `SESSION_SECRET` | Yes | none | Session HMAC secret (at least 32 bytes). |
| `CSRF_SECRET` | No | derived | Dedicated CSRF secret (recommended in production). |
| `ORG_NAME` | No | empty | Optional company label shown on the sign-in page. |
| `OKTA_ISSUER` | Prod | none | OIDC issuer URL (use the Org server URL for app-level group claims). |
| `OKTA_CLIENT_ID` | Prod | none | OIDC client ID. |
| `OKTA_CLIENT_SECRET` | Prod | none | OIDC client secret. |
| `OKTA_ADMIN_GROUP` | Prod | none | Group name in the OIDC `groups` claim granting `/admin` access. |
| `GRAPH_TENANT_ID` | Prod | none | Microsoft Entra tenant ID. |
| `GRAPH_CLIENT_ID` | Prod | none | Microsoft Entra application client ID. |
| `GRAPH_CERT_PATH` | Prod | none | Path to PEM cert and private key for Graph auth. |
| `GRAPH_NEXT_CERT_PATH` | No | none | Overlap PEM path for zero-downtime cert rotation. |
| `ENTRA_RBAC_GROUP_ID` | Prod | none | Entra security group ID gating live mailbox access. |
| `RBAC_CANARY_UPNS` | Prod | none | At least two comma-separated out-of-scope mailboxes expected to return `403`. |
| `DECIDER_PROVIDER` | Prod | `local_dev` (dev) | Choose `google_decisions` or `typesafe_jev`. |
| `DECIDER_MODEL` | Prod | none | Classifier model ID (for example `gemini-decision-2` or `jev-1.14.0`). |
| `GOOGLE_DECISIONS_API_KEY` | Conditional | none | Required when `DECIDER_PROVIDER=google_decisions`. |
| `TYPESAFE_API_KEY` | Conditional | none | Required when `DECIDER_PROVIDER=typesafe_jev`. |
| `TYPESAFE_BASE_URL` | No | none | Optional custom base URL for TypeSafe-compatible hosts. |
| `LLM_BASE_URL` | Prod | none | OpenAI-compatible gateway URL (`BIFROST_BASE_URL` works as fallback). |
| `LLM_API_KEY` | Prod | none | OpenAI-compatible gateway key (`BIFROST_API_KEY` works as fallback). |
| `COACH_MODEL` | No | `anthropic/claude-sonnet-5-5` | Model ID for the Rule Assistant, Coach, and test deck. |
| `SLACK_WEBHOOK_URL` | No | none | Optional HTTPS webhook URL for canary halt and system alerts. |

## Verification

Run the release and dev test suites.

```bash
go vet ./...
go vet -tags devmode ./...
go test -race -count=1 ./...
go test -tags devmode -race -count=1 ./...
node --check web/static/js/pachinko-ui.js
```

## Repository Layout

| Path | Role |
| --- | --- |
| `cmd/mailchute/` | Main entry point and build-tagged release or dev wiring (`wire_prod.go`, `wire_dev.go`). |
| `internal/ir/` | Tree schema (`ir_version: 1`), checker, fallback splicer, and starter templates. |
| `internal/engine/` | Pure rule matcher, decider runner, and text highlighter. |
| `internal/decider/` | HTTPS clients for Google Gemini Decisions, TypeSafe Jev, and `local_dev`. |
| `internal/coach/` | Rule Assistant, wording Coach, and test deck client over `/v1/chat/completions`. |
| `internal/graph/` | Cert auth, folder cache, delta sync, staff sync, and canary probes. |
| `internal/mailrun/` | Lease runner, durable intents, webhook handler, retry queue, and bulk undo. |
| `internal/db/` | SQLite WAL store, expand-only schema updates, and `UserRepo`-scoped queries. |
| `internal/auth/` | OIDC PKCE sign-in, Entra user binding, and CSRF sessions. |
| `internal/web/` & `web/` | Go HTML templates, self-hosted `htmx 4.0.2`, self-hosted fonts, and CSS/JS. |
| `deploy/` | Multi-stage Dockerfile (`golang:1.27-alpine` to `alpine:3.24`) and SQLite backup script. |

## License

Hippocratic License 3.0. See [LICENSE](LICENSE).
