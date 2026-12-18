# Changelog

All notable changes to this project are documented in this file.

## [1.0.0] - 2026-12-17

### Added
- Visual Pachinko branching email-sorting designer with inline rule, AI (**Pick One**, **Yes / No**, **Urgency Scale**), and action editors.
- Interactive rehearsal chute with path-coverage sample email generation, step-by-step drop trace, destination bin highlighting, and full-email trigger highlighting.
- Plain-English **Rule Assistant** drawer and **Make this better** wording coach backed by cached Microsoft Entra GAL context (`User.Read.All`, `Group.Read.All`, `GroupMember.Read.All`).
- Durable background Microsoft 365 runner with lease exclusivity, Exchange RBAC canary gating, practice mode, 14-day Activity Log with pagination and TSV export, and conflict-aware bulk undo.
- Vendor-neutral `ORG_NAME`, `LLM_BASE_URL`, and `LLM_API_KEY` configuration with `BIFROST_*` fallback compatibility.
- Multi-stage non-root Docker image (`deploy/Dockerfile`), CI workflow, and GHCR release workflow.
