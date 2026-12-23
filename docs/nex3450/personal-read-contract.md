# NEX-3450 — Workbench personal read contract

This is a source-level CLI extension; it does not require a new server endpoint, schema change, production deployment, or direct HTTP client in the Workbench.

## Existing official surface

- Installed CLI: no `inbox` command; `auth status --help` has no structured output.
- `user profile get --output json` already uses authenticated GET /api/me but returns a broad profile (including email).
- `issue list --assignee-id UUID --output json` is workspace-scoped, but resolves arbitrary assignees and returns broad issue fields.
- Server source: `cmd/server/router.go` mounts GET /api/me and workspace-scoped GET /api/inbox and GET /api/issues. Authentication, membership and role middleware remain unchanged. `internal/handler/inbox.go` takes the recipient from authenticated user context with type member; `pkg/db/queries/inbox.sql` filters workspace, recipient and non-archived rows. `internal/handler/issue.go` filters workspace and assignee_id. General users retain their existing write-only workspace role and cannot read these lists.

## FE invoking contract (new CLI build)

Run a fixed executable and argument array, never a shell or a browser-supplied arbitrary command. The server-side Workbench process supplies a dedicated human-account credential, explicit selected workspace and server URL; use an isolated profile/HOME. Do not send the token, environment, or raw stderr to the browser. Do not reuse daemon task credentials or production owner credentials. Do not accept a user ID from the browser. Do not use existing broad profile/list endpoints for this view.

| CLI | Success stdout |
|---|---|
| `multica user identity --output json` | object: id, name |
| `multica inbox list --output json` | array of id, workspace_id, recipient_type, recipient_id, type, severity, issue_id (nullable), title, read, archived, created_at |
| `multica issue mine --output json --limit 50 --offset 0` | object: issues, total, limit, offset, has_more; each issue: id, workspace_id, identifier, title, status, priority, assignee_type, assignee_id, updated_at |

Identity is derived from /api/me on **each** list request. Both list commands reject a response outside the authenticated user and selected workspace before emitting any JSON. The issue list is direct member assignment only (not created, subscribed, squads, or indirectly assigned agents). Inbox returns active non-archived notifications including already-read items, ordered newest first; there is no mark-read or archive command. Read flags are not changed (ordinary authentication may maintain PAT last_used_at). Inbox body/details/actor and issue descriptions/metadata are deliberately omitted. Identity omits email and profile details.

The issue limit is 1–100 and offset is nonnegative. Advance by returned limit until has_more is false. Do not treat an error as an empty list: exit 0 with [] or issues:[] is empty; nonzero is a failure. Existing CLI error conventions: 3 = auth/permission (401/403), 4 = not found (including nonmember workspace), other nonzero = generic/network/server/invalid response. Use a generic user-facing error and clear any previous account/workspace data when identity or workspace changes. Render all returned titles/names as text, not HTML. Do not retain responses or stderr in persistent logs.

## Verification

Run the official CLI executable against a separate PostgreSQL fixture and actual server router; no direct HTTP calls from the test driver.

```sh
# DATABASE_URL must point to a disposable, migrated PostgreSQL DB.
# TestMain will write fixture rows; never use a production DB.
cd server
go test ./cmd/server -run '^TestPersonalReadCLI$' -v -count=1
```

Test creates two synthetic users, two workspaces and independently generated PATs; includes same-workspace recipient/assignee separation, membership isolation, role denial, empty state, invalid credential, field allowlist and unchanged notification read status. A successful test is not a deployed CLI or a production account verification.
