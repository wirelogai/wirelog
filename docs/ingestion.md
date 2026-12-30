# Event Ingestion

Pipeline: HTTP request -> auth -> rate limit -> parse -> validate -> enrich -> buffer -> ClickHouse batch insert.

## Track Endpoint

`POST /track` -- handler at `internal/handler/track.go:TrackHandler`.

## Identify Endpoint

`POST /identify` -- handler at `internal/handler/identify.go:IdentifyHandler`.

Identify binds `device_id` to `user_id` and updates user profile state (`user_profiles`) using `$set`, `$set_once`, `$add`, `$unset` operations. See [Profiles](#profiles).

### Request Format

Supports two shapes (see `internal/service/enrichment.go:TrackRequest`):

1. **Single event**: top-level `event_type` + optional fields
2. **Batch**: `events` array of event objects

`NormalizeEvents()` unifies both into `[]TrackEvent`. If `events` array is present, top-level fields are ignored.

### Required Fields

- `event_type` (string): only required field per event

### Optional Fields

- `user_id`, `device_id`, `session_id`: string identifiers, at most 512 bytes each
- `time`: RFC3339 or RFC3339Nano string. The time of arrival is used if it is omitted, cannot be parsed, is before 2015, or is more than a day ahead. With a public key it is also used for a time more than 30 days old, because each month that has events makes every deletion slower. Send older events with a secret key or an access token.
- `event_properties`: `map[string]any` (JSON values accepted; normalized server-side)
- `user_properties`: `map[string]any` (JSON values accepted; normalized server-side)
- `insert_id`: deduplication key, at most 512 bytes. Auto-generated as `evt_` + 16 random chars if omitted.
- `library`: string identifying the SDK (e.g. `wirelog-typescript/1.0`). Stored in `EnrichedEvent.Library`, cut to 128 bytes.
- `clientOriginated` (or `client_originated`): optional boolean origin hint from SDK/client.
- `origin`: optional explicit origin marker (`client` / `server` / `unknown`).

## Not Ready

`app.Options.IngestReady` is asked before anything else on `/track` and `/identify`. While it returns an error, such as when the disk is nearly full, both answer `503` with `Retry-After: 60` and accept nothing. Queries, pages, and health checks keep working. Clients retry a few times, then report or drop the events.

## Validation

`validateEvent()` in `internal/handler/track.go` checks against the resolved policy:

- `event_type` must be non-empty and within `max_event_type_len`
- `event_properties` count within `max_properties_count`
- `user_properties` count within `max_user_props_count`
- All property keys within `max_property_key_len`
- All property values within `max_property_value_len`
- Each ID within 512 bytes

Invalid events in a batch are silently skipped -- no per-event error. The response `accepted` count reflects how many passed validation. Only those count against the event limits, with one for a request that has none.

Request-level checks (before per-event validation):
- Body size against `max_request_bytes` (returns 413)
- Batch length against `max_batch_size` (returns 400). Reading stops at the first event that is too many, because a small event takes 100 times its size in memory
- At most four bodies are decoded at once
- At most 128 MB of bodies are held (`internal/handler/bodies.go`): 64 MB for one project, and 8 MB for what one address (an IPv6 /64) sends with public keys, in all projects. When one of these is full, the address that holds the most of it with public keys loses its largest unfinished body, which gets `503`. So someone who sends many slow bodies cannot keep out others. If all visitors arrive from one address because a proxy hides theirs, they share the 8 MB, and the largest slow body still goes first
- A body has 30 seconds to arrive. With a public key, one of more than 64 KB has 10. Beyond that the answer is `503`, so that the SDKs send it again
- Request headers within 32 KB (returns 431)

## Enrichment

`EnrichEvent()` in `internal/service/enrichment.go` adds server-side fields:

- **UA parsing**: `mssola/useragent` library extracts `_browser`, `_browser_version`, `_os`, `_os_version`. The User-Agent is cut to 1 KB
- **Device type**: `_device_type` = `mobile` (if `ua.Mobile()`), `bot` (if `ua.Bot()`), or `desktop`
- **Platform**: `_platform` = `android`/`ios` (substring match on UA) or `web`
- **IP anonymization**: applied per policy setting (`none`/`mask`/`hash`/`drop`). See [`docs/policies.md`](policies.md).
- **Ingest origin**: normalized to `_ingest_origin` (`client`, `server`, `unknown`) from request payload hints.
- **Cloudflare geo enrichment**: `_geo_*` fields are populated from Cloudflare headers only when:
  - request arrived through a proxy listed in `WIRELOG_TRUSTED_PROXIES`, and
  - `WIRELOG_VISITOR_LOCATION` is `cloudflare`, and
  - event is marked client-originated.
  Each value is cut to 128 bytes.
- **Property normalization**:
  - Canonical string maps (`event_properties`, `user_properties`)
  - Numeric maps (`event_properties_num`, `user_properties_num`)
  - Boolean maps (`event_properties_bool`, `user_properties_bool`)
  - Null key arrays (`event_properties_null`, `user_properties_null`)
  - Objects/arrays are JSON-stringified to preserve permissive ingest semantics
- **Insert ID**: generated if not provided (`evt_` prefix + 16 random chars)
- **Time**: parsed from the `time` field, or the time of arrival (see above). The limits keep one request from creating many monthly partitions

## Buffering

Events are pushed to `FlushBuffer[EnrichedEvent]` (`internal/buffer/buffer.go`), a generic batching buffer that flushes when:

1. Buffer reaches `BUFFER_MAX_SIZE` (default 1000 events), or
2. `BUFFER_FLUSH_MS` interval elapses (default 1000ms)

The flush callback (`App.storeEvents` in `internal/app/app.go`, which calls `service.InsertEvents`) uses ClickHouse batch insert (`PrepareBatch` + `Append` + `Send`).

If a flush fails, what it did not store goes back to the front of the buffer and automatic retries pause with exponential backoff (250ms to 5s) before trying again in single-batch chunks, so a struggling ClickHouse is not hammered with growing batches. Healthy bursts are also split into chunks of at most `max(2 * BUFFER_MAX_SIZE, 2000)` events per ClickHouse insert. The buffer holds at most ten batches and 64 MB, the batch being written included, and counts everything that an event keeps in memory. A request that is larger than that on its own gets `413`. When a request does not fit, `/track` takes none of its events and answers `503` with `Retry-After`; accepted events are never dropped to make room. A stopped buffer refuses events the same way.

When ClickHouse refuses a batch for what is in it, `InsertEvents` splits it until only the refused events are left, stores the others, and drops the refused ones with a line in the log. If it refuses all of them, it is asked to store a fixed event that belongs to no project; when that fails too, nothing is dropped, because a fault of the server must not cost events. Errors that are not an event's fault, such as too little memory, keep everything that is not stored yet.

On shutdown, `App.Close` flushes the remaining events and keeps retrying until its context ends. Erasing a user flushes the buffer first, and events that were received before the erasure are dropped if they are stored after it (`ErasureService.WithoutErased`). Events of a project that was deleted since they were accepted are dropped at the flush, and a deletion waits for one that is under way (`ProjectService.HoldWrites`).

Each flush also links the devices of its events to their users, and merges `user_properties` into profiles. Between two changes, the one received later wins.

## Profiles

`IdentityService` (`internal/service/identity.go`) changes profiles for `/identify` and for events that have `user_properties`. A change reads the stored profile and writes a new one. One caller at a time does this, for all changes that are waiting, so simultaneous changes are never lost.

- An event's `user_properties` behave like `$set`: other properties stay as they are. An event that is stored after a later change only adds properties that the profile lacked.
- `first_seen` only moves back, and `last_seen` only forward.
- **A public key cannot change what a secret key wrote.** Properties last written with an `sk_` key or an `aat_` token are listed in `user_properties_protected`. From a public key, changes to them are left out without an error, and the rest of the request applies. A secret key's `$unset` gives a property up.
- A profile holds at most 64 KB of protected properties and 64 KB of others, so visitors cannot use up the site's space.
- `$add` and `$unset` count toward `max_user_props_count`, together with everything that is set.
- A change that would be too large, or an `$add` whose sum is not a finite number, gets `400` from `/identify` and changes nothing. In an event it is left out, and the event is stored.

## Deduplication

ClickHouse `events` table uses `ReplacingMergeTree(_server_time)` with `ORDER BY (project_id, event_type, time, insert_id)`. Events with the same order key are deduplicated at merge time, keeping the row with the latest `_server_time`.

Queries use `FROM events FINAL` to see deduplicated results without waiting for background merges.

## JS SDK

`public/wirelog.js` -- lightweight browser tracking client. Sends `wirelog-typescript/1.0` as the `library` field on all events.

### Script Attributes

| Attribute | Required | Description |
|---|---|---|
| `data-key` | Yes | Public API key (`pk_...`) |
| `data-host` | No | API endpoint URL (e.g. `https://api.example.com`). Trailing slashes are stripped. If omitted, events go to where the script was loaded from: `https://example.com/wl/wirelog.js` sends to `https://example.com/wl`. A renamed file sends to its origin. Needed only when the script is hosted somewhere other than the WireLog server. |
| `data-consent` | No | Set to `"true"` to require `wirelog.optIn()` before any tracking |
| `data-auto` | No | Set to `"false"` to disable automatic `page_view` on load |
| `data-spa` | No | SPA navigation tracking (`pushState`, `replaceState`, `popstate`). On by default. Set to `"false"` to disable. |
| `data-rl-disabled` | No | Set to `"1"` to bypass the per-instance rate limiter. Off by default. |
| `data-rl-eps` | No | Token bucket refill rate (events/sec). Default `1`. |
| `data-rl-burst` | No | Token bucket capacity. Default `10`. |
| `data-rl-per-min` | No | Rolling 60-second cap. Default `60`. |
| `data-rl-per-hour` | No | Rolling 60-minute cap. Default `1000`. |
| `data-rl-per-day` | No | Rolling 24-hour cap. Default `10000`. |
| `data-rl-max-bytes` | No | Per-event JSON size cap in bytes. Default `65536` (64 KiB). |

### Behavior

- Auto-tracks `page_view` on load (unless `data-auto="false"`)
- Auto-injects event-scoped context on **all** tracked events: `url`, `language`, `timezone`
- Marks tracked events as client-originated (`clientOriginated: true`)
- Batches events (max 10 or every 2 seconds), flushes asynchronously
- Uses `sendBeacon` on unload (`pagehide` / hidden tab) with async XHR fallback
- Uses async XHR for normal interval/batch flushes so HTTP status can be observed
- Retries transient failures (`429`, `5xx`, or network errors) up to 3 times with backoff
- Flushes on both `visibilitychange` (hidden) and `pagehide` for reliable delivery on tab close
- Manages `device_id` in localStorage and `session_id` in sessionStorage (30-min inactivity timeout)
- Persists `user_id` in localStorage on `wirelog.identify(...)` (when consented)
- `identify()` requires a non-empty `user_id`; no empty-user identify requests are sent
- Queue capped at 500 events; oldest events are dropped on overflow
- Consent mode: `data-consent="true"` attribute requires `wirelog.optIn()` before `track()` and `identify()`
- Per-instance rate limiter is **on by default**. Defaults catch hot-loop bugs (`for { wirelog.track(...) }`) without affecting normal page tracking. Inspect drops via `wirelog.rateLimitStats()`. See [`client-sdk-contract.md`](client-sdk-contract.md) for the full layered defense model.

### Auto page_view Properties

Every `page_view` event (initial load and SPA navigations) includes these event properties. Addresses keep their query parameters, so a page such as `/reset?token=...` stores its token. Turn the script off on such pages, or set `data-auto="false"` and `data-spa="false"` and send your own `url`.

| Property | Source | Always present |
|---|---|---|
| `url` | `location.href` without its fragment, unless that is a route such as `#/settings` | Yes |
| `previous_url` | Previous in-app URL (SPA) | Empty on first page load |
| `referrer` | `document.referrer` on first load, previous URL for SPA transitions | Yes (empty string if none) |
| `title` | `document.title` | Yes |
| `referring_domain` | Hostname parsed from `referrer` | Only if referrer is non-empty and parseable |
| `viewport_width` / `viewport_height` | `window.innerWidth` / `window.innerHeight` | Only if available |
| `screen_width` / `screen_height` | `screen.width` / `screen.height` | Only if available |
| `language` | `navigator.language` | Only if available |
| `timezone` | `Intl.DateTimeFormat().resolvedOptions().timeZone` | Only if available |
| `utm_source` | `URLSearchParams(location.search)` | Only if present in URL |
| `utm_medium` | `URLSearchParams(location.search)` | Only if present in URL |
| `utm_campaign` | `URLSearchParams(location.search)` | Only if present in URL |
| `utm_term` | `URLSearchParams(location.search)` | Only if present in URL |
| `utm_content` | `URLSearchParams(location.search)` | Only if present in URL |
| `gclid` / `fbclid` | `URLSearchParams(location.search)` | Only if present in URL |
| `initial_utm_*`, `initial_gclid`, `initial_fbclid` | First attribution in this tab session | Only if known |
| `last_utm_*`, `last_gclid`, `last_fbclid` | Most recent attribution in this tab session | Only if known |

Attribution parameters are extracted from the current URL and persisted in sessionStorage for this tab session as both first-touch (`initial_*`) and most-recent (`last_*`) values.

These attribution fields are merged into profile ops during explicit `identify(user_id, ...)` calls:
- first touch -> `$set_once.initial_*`
- last touch -> `$set.last_*`

Attribution sync dedupe is marked only after a successful identify response.

### API

- `window.wirelog.track(eventType, props, userProps)` -- track a custom event
- `wirelog.identify(userId, userProps, userPropOps)` -- persist user ID and send identify call (consent-gated, requires non-empty `userId`). The user is set even when the rate limiter or the size limit keeps the call from being sent
- `wirelog.reset()` -- clear identity (user ID, session, device ID) for logout flows
- `wirelog.optIn()` -- enable tracking and persist consent
- `wirelog.optOut()` -- disable tracking, clear queue and stored identifiers. Stored as `wl_consent = "0"`, so it lasts across page loads and tabs in every consent mode, until `optIn()`
- `wirelog.rateLimitStats()` -- snapshot of per-instance rate-limit drop counters (`droppedBurst`, `droppedPerMinute`, `droppedPerHour`, `droppedPerDay`, `droppedPayloadSize`)
- `wirelog.configureRateLimit({...})` -- override the rate limiter at runtime (e.g. `{ disabled: true }` or `{ eventsPerSecond: 5, burst: 20 }`); resets internal counters and refills the bucket
- `wirelog.visitor()` -- explicitly select anonymous `device_id` assignment for choices
- `wirelog.choice(key, variants, options)` -- synchronously select a value and enqueue exposure asynchronously; requires `identify()`, `visitor()`, or `options.subject`
- `wirelog.assignment(key, variants, options)` -- return the full choice assignment packet
- `wirelog.choiceAsync(key, variants, options)` -- async convenience wrapper
- `wirelog.configureChoices({ seed: "proj_..." })` -- set a stable assignment seed so API key rotation does not rebucket choices

Also available as `window.wl` (alias).

The script reads `wl_did`, `wl_uid`, `wl_consent`, and the session from storage before every event, identify, choice, and flush, so it follows a sign-out or opt-out in another tab or in the TypeScript client. Where the browser refuses to store, it keeps them in memory. `choice()` returns the fallback, with reason `no_subject`, when the visitor hasn't consented or has signed out since.

Choice variants may be primitive values or `{ key, value, weight }` records.
Missing weights are equal. `identify()` sets the user assignment unit
synchronously before the identify request completes, so `choice()` can safely run
right after `identify()`. For internationalized copy, keep `key` stable and use
`value` for the translation key or localized payload; `choice_version` ignores
`value` and changes only when keys, weights, or salt change.

### Exposure Event Contract

Exposure logging uses the normal ingest path with event type `wirelog.exposure`. SDKs should log exposure only when application code actually uses a decision, not merely when config is fetched.

Canonical event properties:

```json
{
  "environment_key": "production",
  "choice_key": "landing_h1",
  "choice_kind": "choice",
  "choice_version": "8f1a9e4d2c01",
  "variant_key": "best",
  "variant_weight": "1",
  "randomization_unit": "user_id",
  "subject_key_hash": "sha256:...",
  "assignment_id": "chas_...",
  "allocation_key": "landing_h1",
  "reason": "client_choice",
  "payload_hash": "sha256:..."
}
```

`insert_id` should be stable for project + environment + choice + version + subject so ClickHouse projections can dedupe with `ReplacingMergeTree`.

### Querying script-tag event names

If your frontend emits event names with special characters (for example `checkout:started`, `docs.view`, `checkout/success`), query them directly or with quotes:

```text
checkout:started | last 7d | count
"checkout:started" | last 7d | count
```

Fallback pattern when in doubt:

```text
* | where event_type = "checkout:started" | last 7d | count
```

## Gotchas

- Events that fail validation are silently dropped, not returned as errors. The `accepted` count is the only signal.
- Browser SDK delivery is best-effort. Retryable network/HTTP failures are retried up to 3 times; after that, the failed batch is dropped.
- Property type mismatches do not produce request-level errors. Values are normalized for storage/query.
- The buffer is in-memory. A normal stop flushes it, but events are lost if the process crashes before the flush.
- Transient ClickHouse flush failures retain the failed batch for retry; process crashes can still lose in-memory events.
- When ClickHouse stays away, the buffer fills and `/track` answers `503`. The SDKs try again a few times.
- `_platform` detection uses simple substring matching on User-Agent (`"android"`, `"iphone"`, `"ipad"`). Custom UA strings may be misclassified.
- `insert_id` auto-generation uses the same `generateKey` as API keys, which is cryptographically random but not a UUID.
- `time` parsing tries RFC3339 then RFC3339Nano. Other formats, times before 2015 or more than a day ahead, and times more than 30 days old from a public key silently fall back to server time.

## Keeping This Document Updated

This document should evolve with the codebase. When making significant changes, consider whether this doc needs updates.

The code is ground truth. If you find any inconsistencies, update this document.

Update when: track request shape changes, validation rules change, enrichment fields added, buffer config changed, SDK updated.
