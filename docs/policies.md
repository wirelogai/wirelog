# Policies

Configurable rate limits, size limits, and switches. Stored as JSON in the SQLite `policies` table.

## Resolution

Code defaults, overlaid by the instance-wide policy, overlaid by the project's policy.

- Defaults: `DefaultPolicy()` in `internal/policy/policy.go`
- Instance-wide: the `policies` row whose `project_id` is null
- Project: the `policies` row with that `project_id`

A stored policy names only the fields it changes, and a field that is present always wins, including `0`, `false`, and `[]`. For example, `{"retention_days": 0}` on a project keeps its events forever even when the instance-wide policy sets a limit. A row that is not valid JSON is logged and ignored.

A rate limit of `0` refuses everything. Only `retention_days` uses `0` for no limit.

## Changing Policies

Use the instance admin key (`ak_`), which **Instance settings** creates:

```bash
# Instance-wide: keep events for a year.
curl -X PUT -H "X-API-Key: ak_..." http://localhost:3000/api/admin/policy \
  -d '{"retention_days": 365}'

# One project: allow more data, and hide visitors' addresses.
curl -X PUT -H "X-API-Key: ak_..." http://localhost:3000/api/admin/projects/PROJECT_ID/policy \
  -d '{"bytes_per_day": 20000000000, "ip_anonymization": "mask"}'

# What is set, and what takes effect.
curl -H "X-API-Key: ak_..." http://localhost:3000/api/admin/projects/PROJECT_ID/policy
```

`PUT` replaces the whole stored policy: send every field you want to set, and `{}` to inherit everything. Unknown fields and values that cannot work are refused with `400`. Both methods answer with the fields that are set in `policy` and all of them in `effective`.

## Caching

`policy.Cache` (`internal/policy/cache.go`) loads every policy at once and reads them again after a minute. A change through the API takes effect at once.

`ForProject(ctx, projectID)` returns the policy for a project, and `Global(ctx)` the one that applies when no project is known.

## Rate Limiting

`internal/ratelimit` counts in fixed windows, in memory. Event limits count the valid events in a batch, and at least one for each request; an `/identify` request is one event. Everyone can have a public key, so all that arrives with one may use at most half of each event limit and of `bytes_per_day`, rounded up. The rest is left for secret keys and tokens, which may use all of a limit. A batch with a public key therefore has to fit in half of `events_per_minute`. A refused request uses nothing up, whichever limit refused it, and its `Retry-After` says when that limit starts again. A request that fails to be stored gives its events back, because clients send it again, but its bytes stay counted. IP and query limits count requests, and IPv6 callers count by their /64 network. Counters start again when the server restarts. Projects, and browsers that have signed in, always have their own counters. Callers' addresses are counted apart for each project: at most 20,000 in a window, and any beyond that are not limited by address, only by the project's limits. So strangers cannot use up memory, or the limits of anyone else.

## Policy Fields

| Field | Default | Enforced by |
|---|---|---|
| `events_per_minute` | 10,000 | `IngestLimits`, on `/track` and `/identify` |
| `events_per_hour` | 500,000 | `IngestLimits` |
| `events_per_day` | 10,000,000 | `IngestLimits` |
| `bytes_per_day` | 5,000,000,000 (5 GB) | `IngestLimits`, by the size of request bodies. Keeps anyone with a public key from filling the disk |
| `ip_rate_per_minute` | 1,000 | `RateLimitMiddleware`, on `/track` and `/identify` |
| `max_batch_size` | 2,000 | `TrackHandler` -- rejects batches exceeding limit |
| `max_request_bytes` | 1,048,576 (1MB) | `IngestLimits` -- rejects oversized payloads. At most 32 MiB |
| `max_properties_count` | 200 | `validateEvent()` in `internal/handler/track.go` |
| `max_property_key_len` | 256 | `validateEvent()` |
| `max_property_value_len` | 8,192 | `validateEvent()` |
| `max_user_props_count` | 100 | `validateEvent()`, and `IdentifyHandler`, which counts `$add` and `$unset` too |
| `max_event_type_len` | 256 | `validateEvent()` |
| `retention_days` | 0 (unlimited) | At most 7,305 (20 years). Retention worker (`internal/retention/worker.go`). Deletes from `events`, `events_by_user`, `choice_exposures`, and session aggregates, and profiles and device links that old once no event of the user or device is left. |
| `queries_per_minute` | 60 | `QueryHandler` -- returns 429 if exceeded. The web UI has the same limit but its own count, so keys and tokens cannot use it up |
| `queries_per_hour` | 1,000 | `QueryHandler` -- returns 429 if exceeded. Limits that aren't policies, such as queries running at once and result size, are in [`docs/query-language.md`](query-language.md#limits) |
| `ip_anonymization` | `"none"` | `EnrichEvent()` -- modes: `none`, `mask`, `hash`, `drop` |
| `blocked_cidrs` | `[]` | `RateLimitMiddleware`, on `/track` and `/identify` only |
| `blocked_uas` | `[]` | `RateLimitMiddleware`, on `/track` and `/identify` only. The whole User-Agent must be equal. This stops known bots, not anyone who changes the header |
| `allowed_origins` | `[]` | Origins, besides this server's own, that may call `/query` and `/api/*` from a browser. A project's list applies to its keys and must also be allowed instance-wide. `/track` and `/identify` accept any origin. `"*"` allows every site, and pages opened from a file |
| `ingest_enabled` | `true` | `RateLimitMiddleware` |
| `query_enabled` | `true` | `QueryHandler` -- returns 503 if disabled |

## Compiled Policy

`policy.Compile()` converts a `*Policy` to `*CompiledPolicy`, which pre-parses CIDR strings into `net.IPNet` for fast IP blocking checks. This is done once at cache population.

## IP Anonymization Modes

| Mode | Behavior |
|---|---|
| `none` | IP stored as-is |
| `mask` | IPv4: last octet zeroed. IPv6: last 80 bits zeroed |
| `hash` | HMAC-SHA256 of the address, with a random key of this server and the project ID. Equal addresses stay equal within a project |
| `drop` | The event holds no address. Limits still count it, in memory |

Implemented in `internal/service/enrichment.go:AnonymizeIP()`. Whoever can only query cannot turn a hash back into an address. Whoever has the disk or a backup can, because the key is there and there are few enough addresses to try. To keep addresses from everyone, use `mask` or `drop`.

## Gotchas

- `ingest_enabled` is checked in the rate limit middleware, not in `TrackHandler`, so it covers `/track` and `/identify`.
- Allowing an origin for a single project is not enough: add it to the instance-wide `allowed_origins` too, because browsers check access before they send a key.

## Keeping This Document Updated

This document should evolve with the codebase. When making significant changes, consider whether this doc needs updates.

The code is ground truth. If you find any inconsistencies, update this document.

Update when: policy fields added/removed, defaults changed, enforcement points added, resolution logic modified, cache TTL changed.
