# API Endpoints

One process serves every route on one port. Routes are assembled in `internal/app/routes.go`; handlers live in `internal/handler/`. See [`docs/auth.md`](auth.md) for keys and sign-in.

## Event Ingestion

### `POST /track`

Auth: API key (`pk_`, `sk_`, or `aat_` with `track` scope) via the `X-API-Key` header. Only `pk_` keys may be sent as the `key` query parameter instead.

**Single event:**
```json
{
  "event_type": "page_view",
  "user_id": "u123",
  "device_id": "d456",
  "session_id": "s789",
  "clientOriginated": true,
  "time": "2026-01-15T10:30:00Z",
  "event_properties": {"page": "/home"},
  "user_properties": {"plan": "pro"},
  "insert_id": "optional-dedup-id"
}
```

**Batch:**
```json
{
  "events": [
    {"event_type": "click", "event_properties": {"button": "signup"}},
    {"event_type": "page_view", "event_properties": {"page": "/pricing"}}
  ]
}
```

**Response:** `{"accepted": N}` -- count of events that passed validation. Invalid events in a batch are silently skipped (no per-event error reporting). IDs may have at most 512 bytes. A `time` before 2015 or more than a day ahead is replaced by the time of arrival, and with a public key also one more than 30 days old: send older events with a secret key or an access token.

Property values are accepted as JSON scalars/objects/arrays and normalized server-side. This keeps ingest permissive while preserving query ergonomics.
Track payloads also accept origin hints via `clientOriginated`/`client_originated` (boolean) or `origin` (`client`/`server`/`unknown`).

Handler: `internal/handler/track.go:TrackHandler`. See [`docs/ingestion.md`](ingestion.md) for the full pipeline.

### `POST /identify`

Auth: API key (`pk_`, `sk_`, or `aat_` with `track` scope) via `X-API-Key` header.

Use identify to bind `device_id` to `user_id` and update latest user profile properties without emitting an event.

```json
{
  "user_id": "alice@example.com",
  "device_id": "dev_123",
  "user_properties": {"email": "alice@example.com", "plan": "pro"},
  "user_property_ops": {
    "$set": {"plan": "pro"},
    "$set_once": {"signup_source": "ads"},
    "$add": {"login_count": 1},
    "$unset": ["legacy_flag"]
  }
}
```

Response: `{"ok": true}`, or `400` when the profile would exceed 64 KB, or `$add` would give a number that is not finite.

A public key (`pk_`) can link any device to any user and set properties, but not change a property that was last written with a secret key or a token. Such changes are left out without an error. See [`docs/auth.md`](auth.md#what-a-public-key-can-do).

Handler: `internal/handler/identify.go:IdentifyHandler`.

## Query

### `POST /query`

Auth: API key (`sk_` or `aat_` with `query` scope).

**Request:**
```json
{
  "q": "page_view | last 7d | count by _browser",
  "format": "llm",
  "limit": 100,
  "offset": 0
}
```

- `q` (required): query DSL string. See [`docs/query-language.md`](query-language.md).
- `format`: `"llm"` (default, returns Markdown), `"json"`, or `"csv"`.
- `limit`: default 100, max 10,000.
- `offset`: for pagination.

For JSON responses, aggregate-style rows include canonical metric fields:
- `value`: canonical numeric metric value
- `metric`: metric identifier (`count`, `unique`, `sum`, `avg`, etc.)

Legacy metric keys (`count`, `unique_count`, `total`, ...) are preserved for compatibility.
`rows_scanned` reports ClickHouse source rows read while executing the query, not result rows returned.

Mode-specific metadata is additive and optional. Funnel JSON responses include:

```json
{
  "mode": "funnel",
  "metadata": {
    "funnel_steps": ["landing", "signup", "activate"]
  }
}
```

Its rows count users by `level`, the furthest step they reached. `level` 1 is the first name in `funnel_steps`.

A query that exceeds a limit gets 400 with what to change, for example a result with more than 10,000 rows or 10 MB. 429 with `Retry-After: 5` means that too many queries are running, or that slow readers still hold too many large answers, and 504 that this one took too long. The limits are in [`docs/query-language.md`](query-language.md#limits).

Handler: `internal/handler/query.go:QueryHandler`.

## Health

### `GET /healthz`

Liveness probe. Returns plain text `ok` with `200`.

### `GET /readyz`

Readiness probe. Checks SQLite and ClickHouse, and that buffered event inserts
have not been failing for a minute or more. Returns plain text:
- `ready` with `200` when all checks pass
- `not ready: <database|clickhouse|ingest>` with `503` when a check fails;
  the detailed cause is written to the app log (`readyz: ...`)
- `not ready: <starting|restoring|stopping>` with `503` and `Retry-After` while
  the server is not serving. Other routes answer `503` too, except `/healthz`

With `Accept: application/json` it also tells how backups are doing, without
error texts or the bucket's name:

```json
{"status":"ready","backup":{"state":"ok","last_success":"2026-01-15T10:30:00Z","running":false}}
```

A failing check is named in `problem`. `"warning":"disk"` means that the disk is
nearly full: events are refused, and the rest works, so the server stays ready.
`backup` is absent in development. Its
`state` never makes the server unready; the states are listed under
[Backups](#backups).

## Backups

The same routes are mounted twice: `/api/admin/backup` for programs, with the
instance admin key (`ak_`), and `/api/instance/backup` for the web UI, with the
session cookie.

| Method | Handler | Notes |
|---|---|---|
| `GET` | `InstanceHandler.GetBackup` | The state of backups, below |
| `POST` | `InstanceHandler.StartBackup` | Starts a backup and returns `202` with the state at once. It is done when `running` is false, and holds everything accepted before the request. A backup that already runs is followed by another. `409` when backups are off or the bucket cannot be used |

```json
{
  "state": "ok",
  "running": false,
  "last_success": "2026-01-15T10:30:00Z",
  "last_backup": "20260115T102958Z",
  "last_kind": "differential",
  "next_at": "2026-01-15T16:30:00Z",
  "bucket": "ACCOUNT.r2.cloudflarestorage.com/BUCKET/wirelog",
  "erasures_waiting": 0
}
```

`state` is `disabled` (no bucket is set), `pending` (the first backup is due),
`ok`, `late` (the newest is older than two intervals), or `failing`, with the
reason in `error`. `erasures_waiting` counts [user erasures](#gdpr) the bucket
does not hold yet. See [`docs/deployment.md`](deployment.md#backups).

## Projects

The same project routes are mounted twice, with the same handlers and responses:

- `/api/admin/projects` for programs, authenticated by the instance admin key (`ak_`) in the `X-API-Key` header.
- `/api/projects` for the web UI, authenticated by the `wl_session` cookie. Missing sessions return JSON `401`, and unsafe methods reject cross-origin requests.

| Method | Path | Handler | Notes |
|---|---|---|---|
| `GET` | `/` | `ProjectHandler.List` | Every project, newest first. `[]` when there are none |
| `POST` | `/` | `ProjectHandler.Create` | Body: `{"name": "..."}`, at most 100 characters. Returns `201` with `secret_key`, which is shown only here |
| `GET` | `/{projectID}` | `ProjectHandler.Get` | `id`, `name`, `public_key`, `created_at`. Never the secret key |
| `DELETE` | `/{projectID}` | `ProjectHandler.Delete` | Body: `{"project_name":"...","project_name_confirm":"..."}`; both must match exactly. Permanently deletes the project and all its data |
| `POST` | `/{projectID}/rotate-secret-key` | `ProjectHandler.RotateSecretKey` | Replaces the default `sk_` key and returns the new `secret_key` once. The public key and additional keys are unchanged |
| `POST` | `/{projectID}/rotate-public-key` | `ProjectHandler.RotatePublicKey` | Replaces the default `pk_` key and returns the new `public_key`. Pages and apps with the old key stop sending events at once |
| `GET` | `/{projectID}/usage` | `ProjectHandler.GetUsage` | Daily `events_ingested` and `queries_run`. Query params: `?from=YYYY-MM-DD&to=YYYY-MM-DD` (defaults to the current month). `events_stored` is always `0`; released CLIs read it |

Unknown projects return `404`. Request bodies are limited to 1 MiB.

### Policies

Limits and switches, only with the instance admin key. See [`docs/policies.md`](policies.md) for the fields.

| Method | Path | Handler | Notes |
|---|---|---|---|
| `GET` | `/api/admin/policy` | `PolicyHandler.Get` | The instance-wide policy: `{"policy": {...}, "effective": {...}}`. `policy` holds only the fields that are set, `effective` all of them |
| `PUT` | `/api/admin/policy` | `PolicyHandler.Put` | Body: an object with the fields to set, which replaces the stored one. Takes effect at once. `400` for unknown fields or values that cannot work |
| `GET`, `PUT` | `/api/admin/projects/{projectID}/policy` | same | One project's policy, which overlays the instance-wide one |

### Web UI Only

These need the session cookie and have no `/api/admin` counterpart.

| Method | Path | Handler | Notes |
|---|---|---|---|
| `POST` | `/api/instance/admin-key` | `InstanceHandler.RotateAdminKey` | Creates or replaces the instance admin key. Returns `{"admin_key": "ak_..."}` once; the previous key stops working |
| `PUT` | `/api/instance/public-url` | `InstanceHandler.SetPublicURL` | Body: `{"public_url":"https://example.com/wl"}`, the address that browser snippets use. It may have a path, but not one that ends in `/public`. `""` goes back to the address each page was opened with |
| `POST` | `/api/projects/{projectID}/query` | `QueryHandler.Handle` | Same as `POST /query` |
| `GET` | `/api/projects/{projectID}/keys` | `ProjectHandler.ListKeys` | Additional keys: `id`, `name`, `kind`, `key_hint`, `created_at`, `last_used_at` |
| `POST` | `/api/projects/{projectID}/keys` | `ProjectHandler.CreateKey` | Body: `{"name":"iOS app","kind":"public"\|"secret"}`. Returns `201` with the raw `key` once. Max 50 per project |
| `DELETE` | `/api/projects/{projectID}/keys/{keyID}` | `ProjectHandler.RevokeKey` | The key stops working immediately. `404` when unknown |
| `GET` | `/api/projects/{projectID}/tokens` | `TokenHandler.List` | Access tokens, without the raw values |
| `POST` | `/api/projects/{projectID}/tokens` | `TokenHandler.Create` | Body below. Returns `201` with the raw `token` once |
| `DELETE` | `/api/projects/{projectID}/tokens/{tokenID}` | `TokenHandler.Revoke` | The token stops working immediately. `404` when unknown |
| `GET` | `/api/projects/{projectID}/dashboards` | `DashboardHandler.List` | The project's synced dashboards |
| `GET` | `/api/projects/{projectID}/dashboards/{dashboardID}` | `DashboardHandler.Get` | One dashboard's current validated config |

Create a token with any of the scopes `track`, `query`, `admin`, and `dashboards`. `expires_in` is an optional Go duration:

```json
{
  "name": "laptop CLI",
  "scopes": ["query", "dashboards"],
  "expires_in": "720h"
}
```

## Dashboard Sync

`PUT /api/dashboard-sync/{dashboardKey}` uses `sk_` or an `aat_` token with `dashboards` scope. The authenticated credential determines the project; no project ID is accepted in the path, body, or YAML.

```json
{
  "source_yaml": "version: 1\nid: product-growth\ntitle: Product Growth\nsections:\n  - title: Notes\n    cards:\n      - id: note\n        title: Note\n        kind: markdown\n        viz: markdown\n        markdown: Synced from YAML\n"
}
```

The server rejects unknown YAML fields, anchors and aliases, invalid IDs, extra YAML documents, WireLog API keys, and payloads or parsed dashboards over 1 MiB, and accepts 60 changes per project per minute. 403 means that the project is full: it holds at most 100 dashboards and 10 MB, and the oldest earlier versions are removed to stay under it. The response includes the current dashboard and `changed`, which is true for a new content version. `pk_` and `ak_` keys cannot use this route.

`DELETE /api/dashboard-sync/{dashboardKey}` deletes the dashboard and all its versions, with the same keys. It returns 204, or 404 if the project has no such dashboard.

Every dashboard belongs to its project. For older CLIs, the body may contain `visibility` (`personal` or `project`); both are stored as `project`, and `metadata_changed` is always `false`.

## Choices

Choices use the normal ingest and query APIs. SDKs emit `wirelog.exposure`
events through `/track`; results are queried through `/query`.

```json
{"q":"choice landing_h1 | results signup | window 7d | unit user_id","format":"json"}
```

Choice result packets include `choice_key`, `conversion_event`, `variants`, `comparisons`, `diagnostics`, `warnings`, `decision_status`, `method`, and `generated_at`.


## GDPR

Auth: API key (`sk_` or `aat_` with `admin` scope). These are under `/api/gdpr` but use key auth, not the session.

| Method | Path | Handler | Notes |
|---|---|---|---|
| `DELETE` | `/api/gdpr/users/{userID}` | `GDPRHandler.DeleteUser` | Deletes the user's events, choice exposures, sessions, profile, and device links, and what the linked devices sent without a user ID. A device belongs to the user it was linked to last. After a `500`, send it again. See the answers below |
| `GET` | `/api/gdpr/users/{userID}/export` | `GDPRHandler.ExportUser` | Streams everything stored about the user as NDJSON. `record` says what a line is: `profile`, `device`, or `event`, including events that the user's devices sent without a user ID. Recorded in `gdpr_audit_log` for a year. If the export fails midway the connection is cut, so a partial file is not taken for a whole one. A client that stops reading for a minute is cut off, and so is any export after 30 minutes. `404` when nothing is stored about the user |

Each project may send 60 of these requests a minute. One export runs at a time for a project, and two for the whole server; others get `429` with `Retry-After`.

Percent-encode the user ID, since IDs may hold `/`, `?`, or `%`: `user@example.com` is fine as it is, and `org/1` becomes `org%2F1`. The server decodes it once.

A deletion answers with a `status` and a `count` of the events, devices, and profiles it removed:

| Code | `status` | Meaning |
|---|---|---|
| `200` | `deleted` | Done, and no restore will bring the user back |
| `200` | `nothing_found` | Nothing is stored for this ID, so check that it is right |
| `202` | `waiting_for_bucket` | Removed from this server, but the backup bucket could not record it yet, so restoring a backup now would bring the user back. WireLog keeps trying; `erasures_waiting` of the backup status counts down to 0 |
| `500` | | Not done. Send the request again: WireLog goes on by itself, every hour, only if it had already recorded the erasure in `gdpr_audit_log` |

## Web UI Pages

Server-rendered HTML. Templates in `internal/views/templates/`. Handler: `internal/handler/pages.go`.

| Path | Auth | Description |
|---|---|---|
| `/` | None | Redirects to `/dashboard` |
| `/login` | None | Password form; `POST` signs in |
| `POST /logout` | None | Ends this browser's session |
| `/dashboard` | Session | Project list |
| `/settings` | Session | Instance settings: admin key and backup status |
| `/project/{projectID}` | Session | Project entry; redirects empty projects to Setup and active projects to Dashboards |
| `/project/{projectID}/dashboards` | Session | Synced dashboard workspace and dashboard switcher |
| `/project/{projectID}/explore` | Session | Project analytics tools and query explorer |
| `/project/{projectID}/setup` | Session | Installation and event tracking setup |
| `/project/{projectID}/settings` | Session | Project credentials, tokens, metadata, and lifecycle controls |
| `/public/*` | None | Static assets (browser client, CSS) |

## Cross-Origin Requests

Any site may call `/track` and `/identify`, and load `/public/*`. `/query` and `/api/*` accept browser requests only from this server's own origin and from the `allowed_origins` policy -- see [`docs/policies.md`](policies.md).

## Error Format

All API errors return JSON: `{"error": "message"}` with appropriate HTTP status codes. Common codes: 400 (bad request), 401 (missing/invalid auth), 403 (insufficient scope, origin not allowed, or key limit reached), 404 (not found), 413 (payload too large), 429 (rate limit exceeded -- `Retry-After` says when the limit that refused the request starts again -- or too many queries running, with `Retry-After: 5`), 503 (feature disabled, not accepting events, which includes `Retry-After: 60`, or, with `Retry-After: 5`, starting, stopping, a query that needs more memory than is free right now, or a `/track` or `/identify` body that came too slowly or did not fit in memory), 504 (query timed out).

## Keeping This Document Updated

This document should evolve with the codebase. When making significant changes, consider whether this doc needs updates.

The code is ground truth. If you find any inconsistencies, update this document.

Update when: routes added/removed, request/response shapes change, auth requirements change, new handlers created.
