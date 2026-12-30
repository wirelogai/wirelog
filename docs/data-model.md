# Data Model

SQLite holds projects, keys, and settings. ClickHouse holds events. Both are migrated by `db.Migrate()` at startup.

## SQLite Tables

Schema: `internal/db/migrations/001_init.sql` (embedded). The file is `wirelog.db` in the data directory, opened by `db.OpenSQLite()`.

Conventions:

- Tables are `STRICT`. Times are Unix milliseconds in UTC (`internal/db/times.go`), IDs are UUIDs made by the server, and lists and policies are JSON text.
- Readers never wait for a writer (WAL). Every transaction takes the write lock when it begins, so transactions that read before writing cannot deadlock; a writer waits up to 10 seconds for its turn.
- Foreign keys are enforced. Deleting a project deletes its keys, tokens, policy, usage, and dashboards.
- The file and its WAL files are readable only by the server's user.

### `settings`
- Instance values by `key`: the session signing key; the key for hashed addresses; the hash, prefix, creation, and last use of the instance admin key; when a backup was last restored; and the address for browsers. See `internal/service/instance.go`.

### `ended_sessions`
- Sessions signed out of before they expired, by the ID in their cookie. Rows go once the session would have expired anyway.

### `projects`
- `name`, `public_key` (`pk_`, readable), `secret_key_hash` (SHA-256 of the default `sk_`), and `secret_key_prefix` for display.
- Either key can be rotated. Use `project_api_keys` for overlapping keys during a migration.
- Deletion is permanent. ClickHouse rows are deleted first, so a failure leaves the project in place to retry.

### `project_api_keys`
- Additional named `pk_`/`sk_` keys. `kind` is `public` or `secret`; each has the same scopes as the matching default key.
- `key_hash` is the SHA-256 that lookups match. `key_hint` holds the full key for public keys and the first 12 characters for secret keys.
- Revoking deletes the row. Capped at 50 per project, enforced inside the insert's transaction.
- `last_used_at` is refreshed at most every 10 minutes per key, to keep writes off the ingest hot path.

### `access_tokens`
- Scoped `aat_` tokens. `token_hash` is the SHA-256 of the token, `token_prefix` its first 12 characters, and `scopes` a JSON array.
- `expires_at` is null for tokens that do not expire. Revoking deletes the row. `last_used_at` is refreshed as above.

### `policies`
- `policy` is a JSON object naming only the fields it changes. The row with a null `project_id` applies to the whole instance; the others overlay it for their project. One row per scope.
- See [`docs/policies.md`](policies.md).

### `gdpr_audit_log`
- One row per user erasure or export: `project_id`, `action`, `user_id`, `requested_at`, `completed_at`.
- An erasure is recorded before anything is deleted and completed afterward. The hourly sweep, which also runs at each start, retries the ones without `completed_at`, up to 100 in one deletion for each table.
- `bucket_pending` is 1 until the backup bucket holds the erasure. The backup manager writes what `PendingBucketErasures` returns and calls `MarkErasureStored`.
- An erasure of a user of whom nothing is stored leaves no row. Exports are forgotten after a year, erasures never.
- Rows outlive their project, and `project_id` is deliberately not a foreign key, so erasures can be re-applied to a restored backup.

### `usage_daily`
- `events_ingested` and `queries_run` per project and UTC day. Events are counted once per buffer flush (`App.storeEvents`) and queries after each query, without delaying it.
- Read by `GET /api/projects/{projectID}/usage` and its `/api/admin` counterpart.

### `dashboards`
- One row per synced dashboard, unique by `(project_id, dashboard_key)`. `dashboard_key` is the YAML `id`.
- Holds the title, sidebar order, and `current_version`.

### `dashboard_versions`
- Immutable history keyed by `(dashboard_id, version)`: original `source_yaml`, canonical `config_json`, and its SHA-256 `checksum`.
- An unchanged checksum reuses the current version; changed content advances exactly once. The newest 100 versions are kept per dashboard, and fewer when a project's dashboards would pass 10 MB together.

## After a Restore

A backup can hold events that were erased after it was taken. After every restore, before serving, `cmd/wirelog/hooks.go` migrates both databases and runs these steps from `internal/service/erasure.go`:

- `DeleteOrphanedEvents` deletes events of projects SQLite does not have. Run it only against a ClickHouse database that belongs to this instance: pointed at another one, it deletes everything there.
- `ReapplyErasures` applies again every erasure the restored events may not reflect. It deletes only what was stored before the erasure was requested, so a user who returned keeps what is new. One that ClickHouse refuses is left for the hourly sweep, and does not fail the restore. The erasures come from `gdpr_audit_log` in the backup and from `erasures/` in the bucket, where each one is written as it happens, or as soon as the bucket can be reached, so that one made after the last backup is not lost with the disk.

## Migrations and Versions

Migrations run at start-up and after a restore. `db.Migrate()` refuses data that a newer version of WireLog has migrated. A ClickHouse migration is not atomic, so each one must be safe to run again after a crash: `IF NOT EXISTS`, and `DROP` before `CREATE` for views.

## ClickHouse Tables

Migrations: `internal/db/chmigrations/` (embedded via `embed.FS`).

### `events`
```
ENGINE = ReplacingMergeTree(_server_time)
PARTITION BY toYYYYMM(_date)
ORDER BY (project_id, event_type, time, insert_id)
```

| Column | Type | Notes |
|---|---|---|
| `project_id` | UUID | Always set from authenticated API key |
| `insert_id` | String | Dedup key. Auto-generated if not provided (`evt_` prefix) |
| `event_type` | LowCardinality(String) | Required |
| `event_properties` | Map(String, String) | Canonical string properties (source of truth for non-numeric values) |
| `event_properties_num` | Map(String, Float64) | Numeric property bucket for aggregate/query performance |
| `event_properties_bool` | Map(String, UInt8) | Boolean property bucket (`true`=`1`, `false`=`0`) |
| `event_properties_null` | Array(String) | Keys explicitly sent as `null` |
| `user_properties` | Map(String, String) | Canonical string user properties |
| `user_properties_num` | Map(String, Float64) | Numeric user-property bucket |
| `user_properties_bool` | Map(String, UInt8) | Boolean user-property bucket |
| `user_properties_null` | Array(String) | Keys explicitly sent as `null` |
| `user_id`, `device_id`, `session_id` | String | Optional identifiers |
| `_ip`, `_ua` | String | Raw IP (possibly anonymized) and User-Agent |
| `_browser`, `_browser_version` | String | Parsed from UA |
| `_os`, `_os_version` | String | Parsed from UA |
| `_device_type` | String | `desktop`, `mobile`, or `bot` |
| `_platform` | String | `web`, `android`, or `ios` |
| `_library` | String | SDK identifier |
| `_ingest_origin` | String | `client`, `server`, or `unknown` |
| `_url` | String | Full page URL (from `event_properties.url`) |
| `_path` | LowCardinality(String) | URL path component (extracted from `_url`) |
| `_path_clean` | LowCardinality(String) | ID-normalized path (UUIDs, numeric IDs, hex ≥12, ULIDs, etc. → `{id}`) |
| `_hostname` | LowCardinality(String) | URL hostname (extracted from `_url`) |
| `_title` | String | Page title (from `event_properties.title`) |
| `_referrer` | String | Referrer URL (from `event_properties.referrer`) |
| `_referrer_domain` | LowCardinality(String) | Referrer domain (from `event_properties.referring_domain`) |
| `_geo_source` | String | Geo enrichment source (for example `cf_header`) |
| `_geo_country`, `_geo_region`, `_geo_region_code`, `_geo_city`, `_geo_continent` | String | Request geo fields (trusted client-origin requests only) |
| `_geo_timezone`, `_geo_metro_code`, `_geo_postal_code` | String | Additional geo metadata |
| `_geo_latitude`, `_geo_longitude` | String | Approximate geolocation coordinates |
| `time` | DateTime64(3) | Event time (client-provided or server `now()`) |
| `_server_time` | DateTime64(3) | When the server received the event. Erasures go by it, also for events that are stored later |
| `_date` | Date | Derived from `time`, used for partitioning |

**Indexes:** Bloom filter on property-map keys/values for canonical string maps, plus key indexes for numeric/bool property maps and `user_id`.

### `device_user_map`
```
ENGINE = ReplacingMergeTree(updated_at)
ORDER BY (project_id, device_id)
```

- Maps anonymous `device_id` values to identified `user_id` values.
- Used for stitched identity (`distinct_id`) in query compilation.
- Erasing a device's latest user removes its links to earlier users as well, or it would count as theirs again.
- Latest mapping wins via `updated_at`, which is assigned from server receipt order rather than client-controlled event time.

### `user_profiles`
```
ENGINE = ReplacingMergeTree(updated_at)
ORDER BY (project_id, user_id)
```

- Stores latest user profile state per user:
  - scalar fields: `email`, `email_domain`, `first_seen`, `last_seen`
  - normalized maps: `user_properties`, `user_properties_num`, `user_properties_bool`, `user_properties_null`
  - `user_properties_protected`: the keys last written with a secret key or a token, which a public key cannot change
- Populated by identify calls and by events with `user_properties`, which are merged into the stored profile. See [`ingestion.md`](ingestion.md#profiles).
- Replacement version `updated_at` follows server receipt order. `first_seen` and `last_seen` remain analytics fields derived from event time: the first only moves back, the second only forward.
- Used by `users` source and `user.*` query filters.

### `sessions_agg`
```
ENGINE = AggregatingMergeTree()
ORDER BY (project_id, session_id)
SETTINGS index_granularity = 8192, max_parts_to_merge_at_once = 3
```

- Session-level aggregate table populated by `sessions_agg_mv` from `events`.
- `max_parts_to_merge_at_once = 3` (migration `006_sessions_agg_merge_settings.sql`) bounds horizontal merge memory because `AggregatingMergeTree` does not support vertical merges.
- One logical row per `(project_id, session_id)` after state merge.
- Used for:
  - `sessions` source (session metrics)
  - `session.*` fields on event/funnel/retention/path sources
  - `user_last_session.*` fields on identity-backed sources (latest stitched session join)
  - Session attribution fields (`utm_*`, `gclid`, `fbclid`, landing/exit URLs)

Key columns:
- Scalar rollups (`SimpleAggregateFunction`): `min_time`, `max_time`, `event_count`
- Entry/exit states (`AggregateFunction`): landing URL/path/path_clean/hostname, referrer/referring_domain, UTM/`gclid`/`fbclid`, language/timezone, ingest-origin/geo, `first_event`, `last_event`, `exit_url`/`exit_path`/`exit_path_clean`
- Identity seed states: `first_user_id`, `first_device_id` (used for query-time stitching)

`sessions_agg_mv` only ingests events with non-empty `session_id`.

### `choice_exposures`

Migration: `internal/db/chmigrations/004_choice_exposures.sql`.

`choice_exposures` is a ClickHouse `ReplacingMergeTree` projection of `wirelog.exposure` events. The `choice_exposures_mv` materialized view extracts canonical fields from `events.event_properties`, including `environment_key`, `choice_key`, `choice_version`, `variant_key`, `randomization_unit`, `subject_key_hash`, `assignment_id`, `allocation_key`, `reason`, and `payload_hash`.

Choice result queries join deduped exposures to outcome events in `events` by the choice randomization unit and only count outcomes after exposure within the requested window.

Project deletion, user erasure, and retention cleanup explicitly delete matching rows from this derived table as well as from source event tables.

## Gotchas

- **ReplacingMergeTree**: deduplication happens at merge time, not insert time. Use `FINAL` in queries (which the compiler does) to get deduplicated results, at a performance cost.
- **Identity/profile freshness**: `device_user_map` and `user_profiles` are maintained best-effort during flush; event ingestion is not blocked by profile upsert errors. Client event timestamps cannot outrank later identity/profile updates because replacement versions use server receipt order.
- **Session attribution source of truth**: session-level attribution comes from `sessions_agg`, not denormalized custom events.
- **Property storage**: canonical maps store string values for compatibility; numeric/bool/null buckets are populated during ingestion for forgiving query semantics.
- **Partitioning**: monthly by `_date`. Retention worker deletes by `_date`, aligning with partition boundaries for efficient drops.
- **SQLite is one file on one machine**: two servers cannot share it.
- Migration files are embedded at compile time and run in name order. SQLite migrations each run in one transaction; ClickHouse has none, so its migrations must be safe to run twice.

## Keeping This Document Updated

This document should evolve with the codebase. When making significant changes, consider whether this doc needs updates.

The code is ground truth. If you find any inconsistencies, update this document.

Update when: tables added/modified, columns added/removed, indexes changed, migration files added, engine settings changed.
