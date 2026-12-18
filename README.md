# Mailchute

**Mailchute** is a visual, branching AI email classifier and background inbox runner for **Microsoft 365** built in Go with SQLite WAL, HTML-first templates, and htmx 4.

Every incoming email enters at the top of your personal sorting tree and cascades downward through deterministic rule checks, AI classification cards, and safe actions until it reaches a destination bin.

## Features

- **Visual Pachinko Sorting Tree**: Build top-to-bottom workflows combining exact rules (sender, GAL team/group, domain, subject, attachments, RSVP, conversation thread) with AI steps (**Pick One**, **Yes / No**, **Urgency Scale**).
- **Safe Rehearsal Before Live Sorting**: Generate path-coverage test emails, step through traces pin-by-pin, inspect highlighted trigger words, and run **Practice mode** on real mail before ever moving a message.
- **Plain-English Rule Assistant & Coach**: Describe rules in everyday English with cached Microsoft Entra GAL context (`User.Read.All`, `Group.Read.All`, `GroupMember.Read.All`), or click **Make this better** for a Before/After wording preview.
- **Recoverable by Design**:
  - Draft edits are versioned with 20-step **Undo** and one-click **Revert** across published versions.
  - All deletions move to `Deleted Items` via Graph `/move` (never HTTP `DELETE`), and moves into folders under `Deleted Items` are blocked.
  - **Activity Log** retains 14 days of decisions with conflict-aware **Bulk Undo** that restores only what Mailchute changed and pauses sorting automatically.
- **Strict Tenant Isolation & Exchange RBAC Guardrails**:
  - Zero `Mail.*` application permissions in Microsoft Entra ID; mailbox access is scoped via an Exchange Online RBAC Application Access Policy to a single opted-in security group.
  - Startup and hourly **RBAC Canary Check** verifies `403` against out-of-scope mailboxes and halts all sorting and recovery if permissions widen.
  - Host-split ingress isolates public Graph webhooks (`/webhooks/graph`, `/webhooks/graph/lifecycle`, `/readyz`) from the authenticated UI console.

## Quickstart (Local Development Mode)

Run Mailchute completely offline with mock Microsoft 365 mailboxes, a mock GAL directory, and a deterministic local decider/coach:

```bash
ENV=development \
DEV_MODE=1 \
BASE_URL=http://localhost:8080 \
DB_PATH=/tmp/mailchute-dev.db \
SESSION_SECRET=dev-session-secret-must-be-at-least-32-bytes \
go run -tags devmode ./cmd/mailchute
```

Open `http://localhost:8080` and click **Development User Switcher** to sign in as a test user.

> Production binaries built without `-tags devmode` compile out `/dev/*` routes and refuse `DEV_MODE=1`.

## Container Deployment (GHCR)

Pre-built images are published to GitHub Container Registry:

```bash
docker pull ghcr.io/jstillwa/mailchute:latest
```

Or build locally:

```bash
docker build -f deploy/Dockerfile -t mailchute:local .
```

See `config/deploy.example.yml` and `.kamal/secrets.example` for a ready-to-adapt Kamal 2 deployment layout.

## Configuration Reference

| Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `ENV` | Yes | — | `production` or `development` |
| `DEV_MODE` | No | unset | Set to `1` in `-tags devmode` builds for local mock login & decider |
| `LISTEN_ADDR` | No | `:8080` | HTTP listen address |
| `BASE_URL` | Yes | — | Public/internal HTTPS URL for the UI host |
| `HOOKS_BASE_URL` | No | — | Separate HTTPS host URL for Graph webhook ingress |
| `DB_PATH` | Yes | — | SQLite database file path (mode `0600`, WAL enabled) |
| `SESSION_SECRET` | Yes | — | HMAC/session secret (`>= 32` bytes) |
| `ORG_NAME` | No | `""` | Optional organization label shown on the sign-in screen |
| `OKTA_ISSUER` | Prod | — | OIDC issuer URL |
| `OKTA_CLIENT_ID` | Prod | — | OIDC client ID |
| `OKTA_CLIENT_SECRET` | Prod | — | OIDC client secret |
| `OKTA_ADMIN_GROUP` | Prod | — | OIDC group granting `/admin` access |
| `GRAPH_TENANT_ID` | Prod | — | Microsoft Entra tenant ID |
| `GRAPH_CLIENT_ID` | Prod | — | Microsoft Entra application client ID |
| `GRAPH_CERT_PATH` | Prod | — | Path to PEM certificate + private key for Graph client assertions |
| `GRAPH_NEXT_CERT_PATH` | No | — | Optional overlap PEM path during certificate rotation |
| `ENTRA_RBAC_GROUP_ID` | Prod | — | Entra security group ID scoped for Exchange RBAC mailbox access |
| `RBAC_CANARY_UPNS` | Prod | — | Comma-separated (`>= 2`) out-of-scope mailboxes expected to return `403` |
| `DECIDER_PROVIDER` | Prod | `local_dev` (dev) | `typesafe_jev` or `google_decisions` |
| `DECIDER_MODEL` | Prod | — | Classifier model identifier |
| `TYPESAFE_API_KEY` | Conditional | — | Required when `DECIDER_PROVIDER=typesafe_jev` |
| `TYPESAFE_BASE_URL` | No | — | Optional custom endpoint for TypeSafe-compatible hosts |
| `GOOGLE_DECISIONS_API_KEY` | Conditional | — | Required when `DECIDER_PROVIDER=google_decisions` |
| `LLM_BASE_URL` | Prod | — | OpenAI-compatible LLM gateway base URL (`BIFROST_BASE_URL` accepted as fallback) |
| `LLM_API_KEY` | Prod | — | OpenAI-compatible LLM gateway API key (`BIFROST_API_KEY` accepted as fallback) |
| `COACH_MODEL` | No | `anthropic/claude-sonnet-5-5` | Model ID for Rule Assistant and wording Coach |
| `SLACK_WEBHOOK_URL` | No | — | Optional HTTPS webhook URL for operational alerts |

## Architecture

- `cmd/mailchute/`: Binary entry point and build-tagged production/dev wiring (`wire_prod.go`, `wire_dev.go`).
- `internal/ir/`: Strict versioned workflow IR (`ir_version: 1`), validator, subtree splicer, and starter templates.
- `internal/engine/`: Pure deterministic + AI workflow evaluator and text-span highlighter.
- `internal/decider/`: Bounded, HTTPS-validated adapters for TypeSafe Jev, Google Decisions, and `local_dev`.
- `internal/coach/`: Rule Assistant and prompt Coach over OpenAI-compatible `/v1/chat/completions` gateways.
- `internal/graph/`: Microsoft Graph certificate auth, folder cache, delta queries, GAL sync, and RBAC canary checks.
- `internal/mailrun/`: Lease-fenced runner, durable intent state machine (`planned -> moving -> patching -> done`), deferred replay, webhook handler, and conflict-aware bulk restore.
- `internal/db/`: SQLite WAL persistence, expand-only migrations, and `UserRepo`-scoped isolation.
- `internal/auth/`: OIDC PKCE + RS256 login, immutable identity binding, and CSRF-protected sessions.
- `internal/web/` & `web/`: HTML-first Go templates, self-hosted `htmx 4.0.2`, self-hosted fonts, and modular CSS/JS.

## License

MIT — see [LICENSE](LICENSE).
