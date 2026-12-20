# Mailchute User and Operator Guide

This guide explains how users build and test sorting trees. It also explains how ops teams deploy Mailchute with Microsoft 365.

## Part 1: Using the Sorting Board

### 1. How a Sorting Tree Runs

Each new email enters at the **Start** card at the top of the board. The email moves down through your cards until it hits a **STOP** bin.

The first matching card decides the result. Place top rules near the top, such as mail from your boss, your team, or urgent alerts. Those rules keep priority mail in your Inbox before lower cards can file it.

### 2. Board Controls

| Control | What it does | Moves Outlook mail? |
| --- | --- | --- |
| **Draft** | Stores your working copy of the tree. Edit cards and drop test emails freely. | No. Draft edits never touch Outlook. |
| **Publish draft** | Copies your tested draft to your active tree. | Yes, for new mail after publish when Sorting is On and Practice Mode is Off. |
| **Practice mode** | Tests your active tree on real incoming mail and logs results in **Activity**. | No. Every email stays untouched in Outlook. |
| **Sorting: On / Off** | Starts or pauses automatic background sorting for your mailbox. | Yes, when Sorting is **On** and Practice Mode is **Off**. |
| **Fit to width / Zoom: 100%** | Scales wide branching trees to fit the board width without side scrolling. | No. Display setting only. |
| **Mailchute brand mark** | Hover or focus the Pachinko Pegboard mark in the top bar to view the running version and release date. | No. Status tooltip only. |

### 3. Card Types

- **Rule Check**: Matches exact email fields. Selecting a field under **Check what** updates the editor to show only the controls for that field: an Entra directory sender picker with removable chips for sender addresses, a department/group dropdown for **From team / group**, a numeric input for message age in days, a text input for domain/subject/preview rules, or a plain explanation with no value box for boolean flags (attachments, calendar replies, known threads).
- **AI Pick One**: Files an email into one of your named folders. Unsure emails go to **Other / Unsure**.
- **AI Yes / No**: Answers one plain question about the email and splits into **Yes** and **No**.
- **AI Urgency Scale**: Sorts mail into ranked levels, such as High, Medium, or Low.
- **Action**: Sets the mailbox result for the email. Choose **Move to folder**, **Keep in Inbox**, **Archive**, or **Delete** (moves to `Deleted Items`). The editor shows **Outlook folder** only for **Move to folder**. Choose **Modify only & continue** to tag, flag, or mark read; the editor hides folder and thread-tracking inputs and automatically continues to the next card.
- **Do All (AND)**: Splits an email across 2 to 4 parallel lanes so one message can both file into a folder and trigger an external notification.
- **Integration**: Sends a matched email to an encrypted destination configured on **Integrations** (Generic HTTPS Webhook, Slack Workflow Builder, Microsoft Teams Workflows, or Jira Cloud / Jira Service Management). For Jira Cloud connections, the editor discovers `(Jira)` and `(JSM)` spaces, issue types or JSM request types, and required portal fields dynamically. Check **Continue to next step** to trigger the integration and keep sorting down the tree, or leave it unchecked to stop the path there.

### 4. Safety Notices

When your draft includes an AI step that can reach **Deleted Items**, an AI step that can trigger an external integration, or an integration configured to send the full email body externally, Mailchute displays a collapsible **Safety notices on your sorting tree** bar above the chute. Expand the bar to read each notice and click any step link to jump directly to that card and open its editor.

### 5. Testing Before Going Live

1. Open the **Incoming email chute & Drop trace** bar at the top of the board.
2. Click **Generate test emails** to build sample emails for each branch, or open **Write custom email**.
3. Click **Drop 1 email**, **Step next**, or **Drop all**.
4. Inspect the lit path on the tree, the trace on the right, and the **Destination bins** counts at the bottom.
5. Click **Read** on any test email to open the full text and see which card matched.

### 6. Rule Assistant and Wording Coach

1. Click **Ask Assistant** in the top bar to open the side panel.
2. Type the rule you want in plain words. Example: If anyone from the software team sends me an urgent email, keep it in the inbox.
3. Click any quick-reply button if the Assistant asks a short question. Review the proposed cards before you click **Apply to Draft**.
4. Open any AI card and click **Make this better** to get clearer wording. Compare the old and new text before you click **Apply suggestions**.

### 7. Undoing Mistakes

- **Undo a draft change**: Click **Undo** in the top bar to step back through recent draft edits. Click **Revert** to restore the prior active tree.
- **Undo live Outlook moves**: Open **Activity** to inspect the last 14 days of results. Select any live rows and click **Undo selected moves & pause sorting**. Mailchute reverses only the fields it changed and pauses sorting until you fix the rule.

## Part 2: Operator Deployment Guide

### 1. Microsoft Entra ID App Setup

Create a dedicated app in Microsoft Entra ID for Mailchute.

1. Upload an RSA-4096 cert for client-assertion auth. Do not use a client secret.
2. Grant **only** these three Microsoft Graph app roles:
   - `User.Read.All`
   - `Group.Read.All`
   - `GroupMember.Read.All`
3. Grant **zero** `Mail.*` roles in Entra ID. Entra and Exchange grants add together, so leaving Entra mail roles empty keeps Exchange RBAC as the sole gate.

### 2. Exchange Online RBAC for Applications

Scope mailbox access in Exchange Online RBAC so Mailchute reaches only opted-in user mailboxes.

1. Create two out-of-scope **Shared Mailboxes** that stay out of your scope, such as `mailchute-canary-1@example.com` and `mailchute-canary-2@example.com`. Set `RBAC_CANARY_UPNS` to both addresses.
2. Create a mail-enabled security group for opted-in users (for example `Mailchute Enabled Users`), add only enrolled employees, and set `ENTRA_RBAC_GROUP_ID` to the same group's Entra ID so UI access and Exchange RBAC stay aligned.
3. Register the Entra service principal in Exchange Online with `New-ServicePrincipal`.
4. Create a scope restricted to `UserMailbox` members of that opt-in group so opted-out employees and shared canary mailboxes stay out of scope.

```powershell
# Resolve the DistinguishedName of the opt-in mail-enabled security group:
$groupDN = (Get-Group -Identity "Mailchute Enabled Users").DistinguishedName

# Scope ONLY to opted-in UserMailboxes in that group (excludes opted-out employees and SharedMailbox canaries):
New-ManagementScope -Name "Mailchute Enabled Users" `
  -RecipientRestrictionFilter "((RecipientTypeDetails -eq 'UserMailbox') -and (MemberOfGroup -eq '$groupDN'))"

New-ManagementRoleAssignment -Name "Mailchute-MailReadWrite" `
  -Role "Application Mail.ReadWrite" `
  -App "[ENTERPRISE_APP_OBJECT_ID]" `
  -CustomResourceScope "Mailchute Enabled Users"
```

5. Test the scope against an opted-in user, an opted-out employee, and both canary mailboxes before starting the container.

```powershell
# Must return InScope = True for an opted-in user in "Mailchute Enabled Users":
Test-ServicePrincipalAuthorization -Identity "[ENTERPRISE_APP_OBJECT_ID]" -Resource "alice@example.com"

# Must return InScope = False for an opted-out employee who is NOT in the opt-in group:
Test-ServicePrincipalAuthorization -Identity "[ENTERPRISE_APP_OBJECT_ID]" -Resource "bob-opted-out@example.com"

# Must return InScope = False for BOTH shared canary mailboxes:
Test-ServicePrincipalAuthorization -Identity "[ENTERPRISE_APP_OBJECT_ID]" -Resource "mailchute-canary-1@example.com"
Test-ServicePrincipalAuthorization -Identity "[ENTERPRISE_APP_OBJECT_ID]" -Resource "mailchute-canary-2@example.com"
```

Mailchute probes both canary mailboxes at start and every hour. If either canary fails to return `403`, Mailchute latches a halt, stops all sorting and intent recovery, and displays `Halted (RBAC canary)` in `/admin`.

### 3. OIDC Sign-In and Admin Group Claim

Mailchute uses standard OpenID Connect with PKCE and requests the `openid profile email groups` scopes.

- Point `OKTA_ISSUER` at the server that mints your app's `groups` claim.
- On Okta, use the Org server (`https://[org].okta.com`). Set an app-level **Groups claim expression** (not a filter) so AD-synced groups appear in the ID token.

```text
getFilteredGroups({"[ADMIN_GROUP_OKTA_ID]"}, "group.name", 40)
```

- Set `OKTA_ADMIN_GROUP` to the exact group name returned in `groups`.
- If you change `OKTA_ISSUER` on a live database, update `users.okta_issuer` in SQLite before users sign in again.

### 4. Split-Ingress Networking

Expose Mailchute on two HTTPS hosts that forward to container port `:8080`.

| Host | Network Exposure | Allowed Routes |
| --- | --- | --- |
| `BASE_URL` (for example `mailchute.example.com`) | Internal VPN or private mesh only | `/`, `/login`, `/static/*`, `/readyz`, `/health`, `/auth/*`, `/templates/load`, `/draft/*`, `/workflow/*`, `/test/*`, `/assistant/*`, `/gal/search`, `/tutorial/*`, `/integrations`, `/integrations/*`, `/activity`, `/activity/*`, `/help`, `/admin`, `/admin/*` (`/webhooks/*` returns `404`) |
| `HOOKS_BASE_URL` (for example `mailchute-hooks.example.com`) | Public HTTPS reverse proxy | `POST /webhooks/graph`, `POST /webhooks/graph/lifecycle`, `GET /readyz` (all other routes return `404`) |

### 5. SQLite Storage and Backups

- Mount `/data` on local SSD storage owned by UID/GID `1000:1000`. Do not place SQLite WAL files on NFS or SMB shares.
- Run `deploy/backup-sqlite.sh` on a nightly timer or cron job. The script uses `VACUUM INTO`, checks `PRAGMA quick_check`, sets mode `0600`, and keeps 14 days locally.
- Mailchute uses expand-only schema updates so container rollbacks stay safe within a release series.
