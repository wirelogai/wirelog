# Client SDK Contract

Design contract that **every** WireLog client SDK (browser, server-side
library, CLI, or future Swift / Kotlin / Ruby / Rust port) MUST implement.

The goal is a uniform safety story: a hot loop in user code can never
trash the user's app or the WireLog server, regardless of language. Config field
names, drop-reason identifiers, stats fields, and limiter semantics are
identical across implementations so docs, support, and dashboards work
everywhere. Numeric defaults are selected by deployment topology: a browser
instance represents one user, while a backend process may aggregate the
entire application's traffic.

> **Reference implementation:** `clients/go/ratelimit.go` and
> `clients/go/wirelog.go`. Mirror its structure and behaviour, then
> apply the appropriate default profile below.

## Why

User code that calls `track()` inside a render loop, polling loop, or
recursive callback can fire millions of events per second. Without
client-side defenses:

- the SDK's queue churns uselessly (drops aren't visible);
- the user's CPU burns on UUID generation, sessionStorage I/O,
  enrichment, and HTTP serialization;
- the server's rate limit for the project (`docs/policies.md`) is used up, and
  other events are refused.

The contract below ensures every SDK acts as the first line of defense.

## Defense layers

Status as of 2026-05: L1, L2, L5, L6 are MANDATORY for all SDKs and
have shipped in Go, Python, TypeScript, Browser, and (partially) CLI.
L3, L4, L7, L8, L9 are designed but deferred — implement when the
specific failure mode is observed in production.

| # | Layer | What it catches | Status |
|---|---|---|---|
| L1 | Token bucket (burst + refill) | Hot loops (`for { track() }`) | **Required** |
| L2 | Rolling windows (per-min, per-hour, per-day) | Sustained drips, slow leaks, render loops | **Required** |
| L3 | Persistent counter (localStorage / disk file / UserDefaults) | Crash-restart loops, serverless cold-start floods | Deferred |
| L4 | Content-hash dedup window (~100 ms) | Stuck-state spam, identical React renders | Deferred |
| L5 | Per-event payload size cap | Pathologically large `event_properties` blowing memory | **Required** |
| L6 | `Retry-After` honouring on 429 | Server-driven backpressure | **Required** |
| L7 | Circuit breaker after consecutive failures | Outage thrash, retry storms | Deferred |
| L8 | Send-side drain pacing | Network-recovery batch floods | Deferred |
| L9 | Same-payload identify dedup | `identify()` called per render | Partial (shares L1 bucket) |

## Mandatory default profiles

Users opt in to looser or stricter limits by setting fields explicitly.
SDKs MUST document which profile they select; do not copy the distributed
profile into an aggregating server SDK merely for cross-language symmetry.

| Field | Distributed client | Aggregating backend | Rationale |
|---|---:|---:|---|
| `events_per_second` (L1 refill rate) | `1` | `200` | Client instances should reject hot loops quickly. Backend processes need legitimate concurrency while remaining bounded. |
| `burst` (L1 bucket capacity) | `10` | `2000` | Absorbs a page-load burst or a backend concurrency spike, respectively. |
| `events_per_minute` (L2) | `60` | `10000` | The backend value matches WireLog's default project policy. |
| `events_per_hour` (L2) | `1000` | `500000` | The backend value matches WireLog's default project policy. |
| `events_per_day` (L2) | `10000` | `10000000` | The backend value matches WireLog's default project policy so the SDK is not a lower hidden cap. |
| `max_event_bytes` (L5) | `65536` (64 KiB) | `65536` (64 KiB) | Keeps a ten-event worst-case batch below the service's 1 MiB request cap. |

Current assignments:

- Browser script and TypeScript use the distributed-client profile because
  they ship into many end-user processes that feed one project.
- Go uses the aggregating-backend profile because one long-lived process often
  represents most or all of an application's server traffic.
- Python retains the distributed-client defaults for compatibility. Revisit
  that assignment before relying on one long-lived Python process for
  high-volume server telemetry.

## The host is required

WireLog is self-hosted, so no client has a default server. The host comes from
the `host` option or, where the client reads the environment, `WIRELOG_HOST`.

- Without one, creating the client fails with one clear error: Go returns
  `ErrNoHost`, Python raises `ValueError`, TypeScript throws, and the CLI exits
  with an error. A client MUST NOT start and drop events silently.
- A client created with `disabled` may omit the host, so tests need no settings.
- A singleton that exists before setup, such as TypeScript's `wl`, checks the
  host in `init()`, so importing the package never throws.
- The browser script sends to where it was loaded from, path included, unless `data-host`
  is set.

## Requests and answers

The server's answer is input like any other. Every SDK MUST:

- **Never follow a redirect with the key.** A 3xx status is an error, not
  retried, whose message says to set the host to the final address. The browser
  script can't refuse a redirect, but its key is in the request's query, which a
  redirect doesn't carry along.
- **Bound time and size.** A request ends after 30 seconds. TypeScript's
  `query()` gets 60. The time is for the whole answer, not for each part of it.
  At most 64 KiB is read of an answer, and 32 MiB of a query
  result. A longer or incomplete query result is an error, never a shorter
  result.
- **Count a 2xx answer to `/track` as delivered**, whatever its body says, so a
  broken proxy doesn't cause duplicates.
- **Keep the sender alive.** No answer, event, or callback may end the
  background sender.
- **End.** `flush()` and `close()` return within a bounded time: Python's
  `flush()` after 30 seconds by default, Go's `Flush` with its context, and
  `close()` after 10 seconds, retries included. In TypeScript nothing is sent
  after that: the client gives up the request under way, starts no timer, and
  reports how many events were not sent.
- **Serialize when the event is tracked**, or otherwise make sure that a caller
  changing its map later can't affect the batch.

In TypeScript and the browser, `identify()` MUST NOT throw or reject, since
callers rarely await it and an unhandled rejection ends a Node.js process.
`trackBatch()` and `query()` do throw, and so do the synchronous calls in Python.

## Shared browser identity

The browser script and the TypeScript client share `wl_did`, `wl_uid`, the
session keys, and `wl_consent`. Both MUST read them from storage before every
event, identify, choice, and flush, so that signing out in one ends the user in
the other and in other tabs. Memory counts only where the browser refuses to
store.

`optOut()` stores `wl_consent = "0"`. It lasts across page loads in every
consent mode until `optIn()`, and the TypeScript client honours it too.

`expose()` for another subject MUST NOT change the signed-in user.

Importing a client, or creating a disabled one, MUST NOT store anything.

A page's address is sent without its fragment, which can hold a sign-in token,
unless the fragment is a route (`#/...` or `#!/...`). A navigation that leaves
this address unchanged is not a page view.

## Required public surface

Every SDK MUST expose these knobs and accessors. **Field names are
normative** (translated to language idiom — `snake_case` for Python /
shell, `camelCase` for JS/TS/Go, etc.) but the **identifiers and
semantics are identical across SDKs**.

### Config

| Field | Type | Notes |
|---|---|---|
| `disabled` | bool | When true, all rate-limit checks are bypassed. Stats are not incremented. |
| `events_per_second` | float | Token bucket refill rate. |
| `burst` | int | Token bucket capacity. |
| `events_per_minute` | int | Rolling 60s window cap. |
| `events_per_hour` | int | Rolling 60min window cap. |
| `events_per_day` | int | Rolling 24h window cap. |
| `max_event_bytes` | int | 0 → use default; negative → disable size check. |

Zero values fall back to the default for that field. Setting a single
field to a very large value effectively disables that one window
without disabling the rest of the limiter.

### Stats accessor

A method that returns a snapshot of cumulative drop counters since
client creation. Counter names MUST match exactly:

| Counter | Increment trigger |
|---|---|
| `dropped_burst` | L1 token bucket exhausted |
| `dropped_per_minute` | L2 per-minute window full |
| `dropped_per_hour` | L2 per-hour window full |
| `dropped_per_day` | L2 per-day window full |
| `dropped_payload_size` | L5 event size > `max_event_bytes` |

Stats are monotonic. SDKs SHOULD also expose a `total` accessor
(sum of all counters) for convenience.

### Drop reasons

When a drop reason is surfaced (in error messages, callbacks, or logs),
use these stable identifiers. **Do not invent new strings per SDK.**

```
ok                  // event allowed (not actually a drop)
burst               // L1 token bucket
per_minute          // L2 minute window
per_hour            // L2 hour window
per_day             // L2 day window
payload_too_large   // L5 size cap
```

### Errors / sentinels

When an SDK exposes errors (sentinel values, exception classes, error
constants) for rate-limit / payload drops, use these names:

| Concept | Identifier |
|---|---|
| Rate-limit drop | `ErrRateLimited` / `RateLimitedError` / equivalent |
| Payload-too-large | `ErrPayloadTooLarge` / `PayloadTooLargeError` / equivalent |
| API 4xx/5xx | `WireLogError` / `APIError` (existing pattern). MUST carry parsed `Retry-After` (in language-native duration unit). |

### Retry-After contract (L6)

Every SDK that retries on 429 or 5xx MUST:

1. Parse the `Retry-After` response header. Support both delta-seconds
   (`"5"`) and HTTP-date (`"Wed, 21 Oct 2026 07:28:00 GMT"`) forms.
2. Negative or non-positive values resolve to 0 (no override).
3. When present and > 0, use it in place of the SDK's computed
   exponential backoff.
4. Cap the resulting delay at 30 seconds to prevent pathological waits.
5. Surface the parsed duration on the API error type so callers can
   inspect it.

A reusable parser exists in every reference SDK (`parseRetryAfter` in
Go, `parse_retry_after` in Python, `parseRetryAfterMs` in TS, etc.).
New SDKs SHOULD model their parser on those.

## Choices

Every SDK that supports client-side experimentation MUST provide the same
choice contract:

- `identify()` must synchronously set the local `user_id` assignment unit before
  it sends the identify request, and also when the rate limiter keeps it from
  sending one.
- `visitor()` must explicitly select anonymous `device_id` assignment.
- `choice(key, variants, options?)` must synchronously return the selected value
  and enqueue `wirelog.exposure` asynchronously.
- `assignment(key, variants, options?)` must return the full packet for callers
  that need the variant key or diagnostics.
- `choice()` must fail fast unless `identify()`, `visitor()`, or
  `options.subject` has supplied an explicit subject. When one of them has, but
  the visitor has since signed out or not consented, a browser SDK returns the
  fallback with `reason: "no_subject"` and records no exposure.
- Variants may be primitive values or `{ key, value, weight }` records. Missing
  weights default to equal weight.
- `choice_version` must be derived from stable assignment inputs only: variant
  keys, variant weights, and salt. It must not include `value`/payload, so
  copy changes and translation edits do not rebucket users or create a new
  version when keys and weights are unchanged.
- SDKs must support a stable choice seed (`choiceSeed`, `choice_seed`,
  `data-choice-seed`, or equivalent). If absent, the API key is the fallback
  seed. Projects should set a stable project ID seed when assignments must
  survive API key rotation.
- SDKs should warn once when the same `choice_key` is evaluated with different
  randomization units in one runtime.
- Bucketing uses deterministic SHA-256 with UTF-8 inputs joined by ASCII unit
  separator (`\x1f`): choice seed, environment, choice key, salt, subject key.
- Exposure events use `event_type: "wirelog.exposure"` with `choice_key`,
  `choice_version`, `variant_key`, `variant_weight`, `randomization_unit`,
  `subject_key_hash`, `assignment_id`, `allocation_key`,
  `reason: "client_choice"`, and `payload_hash`.

Required public surface:

| Method | Notes |
|---|---|
| `identify` | Sets the user assignment unit synchronously, then records identify |
| `visitor` | Selects device assignment explicitly |
| `choice` | Synchronous value return, async exposure logging |
| `assignment` | Full local choice assignment packet |
| `choiceAsync` / `choice_async` | Promise/async convenience wrapper |

Assignment objects use these fields: `choice_key`, `choice_version`,
`environment_key`, `variant_key`, `variant_weight`, `value`, `reason`, `assignment_id`,
`allocation_key`, `randomization_unit`, `subject_key_hash`, and
`exposure_allowed`.

## Where the check runs

The rate-limit check MUST be the **first line** of every event-producing
entry point — including `track()`, `track_batch()` / `trackBatch()`, and
`identify()` (after it sets the local user) — **before** any allocation. Specifically: before UUID
generation, timestamp formatting, storage I/O, property merging, JSON
serialization, or queue insertion.

The payload size check (L5) runs **after** enrichment so it measures
the true wire size, but **before** queueing.

```
def track(event):
    if disabled or closed: return
    reason = limiter.allow()         # L1+L2 — FIRST, no allocation
    if reason != "ok":
        on_error(RateLimitedError(reason))
        return
    enrich(event)                    # generate UUID, timestamp, etc.
    size = sizeof_json(event)
    if size < 0:                     # unserializable: circular ref, BigInt, ...
        limiter.record_payload_drop()
        on_error(PayloadTooLargeError(0, limit))
        return
    if size > limiter.max_event_bytes():   # L5
        limiter.record_payload_drop()
        on_error(PayloadTooLargeError(size, limit))
        return
    enqueue(event)
```

### Batch endpoints

`track_batch` / `trackBatch` (the explicit bulk-send entry point) MUST
apply the same protections per-event AND enforce the server-side batch
cap (`MaxBatchSize` = 2000):

```
def track_batch(events):
    if disabled or closed: return {accepted: 0}
    if len(events) > 2000:
        raise (or throw) — exceeds server's MaxBatchSize
    survivors = []
    for e in events:
        reason = limiter.allow()         # L1+L2 per event
        if reason != "ok":
            on_error(RateLimitedError(reason))
            continue                     # drop this event, keep going
        enriched = enrich(e)
        size = sizeof_json(enriched)
        if size < 0 or size > limiter.max_event_bytes():
            limiter.record_payload_drop()
            on_error(PayloadTooLargeError(...))
            continue
        survivors.append(enriched)
    if not survivors: return {accepted: 0}
    return post("/track", {events: survivors})
```

**Rationale:** batch endpoints are the highest-throughput entry point
and the easiest place to forget input size validation. They MUST NOT
bypass any check that `track()` enforces, except for the batching
mechanics itself (the events go out in one HTTP request rather than
being queued).

### Unserializable payloads

If `JSON.stringify(event)` throws (circular references, BigInt values,
Symbol keys, etc.), the SDK MUST treat it as a payload drop rather than
allowing the event to flow into the queue or send pipeline. An
unserializable event will explode later inside the inflight HTTP send
path, potentially wedging the flush state machine or rejecting async
flushes. Catch the failure at the entry point:

- Increment `dropped_payload_size`.
- Fire `PayloadTooLargeError(0, limit)` (or the language equivalent).
- Return without queueing.

This applies even when the rate limiter is `disabled`. Format validity
is a sanity check, not a rate-limit decision.

## Testability requirements

Every implementation MUST be **testable without `sleep`**. A reviewer
should reject any client SDK that uses real time in tests for
rate-limit behaviour.

### Mandatory test infrastructure

1. **Injectable clock**: the limiter constructor accepts a `now`
   function (returning monotonic time in the language's natural unit).
   Default is the system monotonic clock; tests inject a `FakeClock`
   with an `advance(duration)` method.
2. **Standalone limiter component**: the rate limiter is a separate
   class/module that can be instantiated and tested without spinning
   up the full client. Integration tests verify wiring; unit tests
   exercise the limiter directly.
3. **Queryable Stats()**: tests assert on counter snapshots, not on
   side-effects.

### Mandatory test cases

Every SDK MUST include tests covering:

- `WindowCounter`: empty totals, basic adds, eviction past window,
  distribution across buckets.
- Token bucket: burst fully exhausts, refill restores capacity, refill
  caps at burst (no unbounded accumulation while idle).
- Each window: per-minute, per-hour, per-day enforcement; recovery
  after window expiry.
- **Sustained-drip scenario**: simulate a 1-event-per-second loop for
  ≥ 2 hours of fake-clock time. Assert per-hour cap triggers and
  blocks ≥ 70% of attempts. This is the canonical "is L2 actually
  doing anything" test.
- Disabled mode: 100,000 events allowed, zero stats incremented.
- Stats: each counter increments independently for its reason.
- Concurrency: parallel `allow()` calls under load preserve invariants
  (only `burst` events pass when no time has advanced).
- `parseRetryAfter`: seconds, HTTP-date, empty/negative/garbage,
  past-date. The CLI's `retryDelay` MUST also test the 30-second cap
  for huge server values and the fallback to exponential backoff when
  the header is invalid.
- Client-level integration: `track()` flood drops past burst; oversize
  payload triggers L5; disabled config passes everything; `Retry-After`
  is parsed and exposed on errors.
- **Identify rate-limit**: identify N times where N > burst; assert
  `dropped_burst` increments and the language-appropriate
  `RateLimitedError` is raised/returned, or reported with `{ ok: false }` in
  TypeScript.
- **Answers**: a redirect to a second server that must get no request; an
  answer that never ends or is too large; invalid JSON with status 200.
- **Ends**: `flush()` and `close()` against a server that never answers, and in
  TypeScript no request after `close()` when the server keeps refusing.
- **Batch endpoints**: tests for (a) disabled/closed short-circuit;
  (b) `len(events) > 2000` rejected with an error; (c) burst exhausted
  mid-batch drops the excess events but still sends the survivors;
  (d) oversize event in batch is dropped individually, others flow
  through; (e) limiter disabled = all events sent.
- **Unserializable payload**: `track()` with a circular reference and
  with a `BigInt` (or language-equivalent unserializable value); assert
  `dropped_payload_size` increments, the queue is empty, and no HTTP
  request fires. Test for both default and disabled-rate-limit modes.
- **Init-time config (TS/JS singleton path only)**: `init({ rateLimit: ... })`
  on a freshly-constructed singleton MUST take effect; assert burst
  drops trigger at the configured threshold, and that
  `init({ rateLimit: { disabled: true } })` actually disables the
  limiter that defaults applied at construction time.

## Anti-patterns (do not ship a SDK that does these)

- **Loud per-drop callbacks for rate-limit drops.** Hot loops produce
  millions of drops; firing `on_error` per-drop will hang the user's
  thread. Stats() is the inspection mechanism. Errors MAY fire on
  drops, but the docs MUST steer hot-path users to `Stats()`.
- **Burst = 1 by default.** Breaks normal page-load tracking.
- **Zero burst with refill.** Synchronous events arriving on the same
  millisecond will all drop except the first.
- **Wall-clock instead of monotonic.** NTP adjustments cause spurious
  drops or capacity grants.
- **Counting requests instead of events** (server-side or client-side
  batching layer): a batch of 1,000 events
  would count as one. This applies to client-side batch endpoints too.
- **Silent dependency on a global singleton clock** (untestable).

## CLI exception

The CLI is structurally different — each `wl track ...` invocation is
a fresh process, so an in-memory token bucket would reset on every
call and provide no defense across invocations. The CLI uses a simpler
**explicit `--max-events-per-second` throttle** that paces stdin batch
imports. It is `0` (unlimited) by default.

The CLI MUST still implement L6 (Retry-After honoured) and SHOULD
retry on 5xx (see `tools/cli/internal/client/`).

## Checklist for new client implementations

When porting WireLog to a new language (Swift, Kotlin, Ruby, Rust, …):

- [ ] No default host; a missing one is an error at setup
- [ ] No redirects, bounded time and size, and a sender that no answer can stop
- [ ] Standalone `RateLimiter` type with injectable clock
- [ ] `WindowCounter` (or equivalent) with bucketed sliding-window math
- [ ] The appropriate default profile from this doc baked into the constructor
- [ ] Public `RateLimitConfig` with `disabled` field as escape hatch
- [ ] Public `RateLimitStats` with the five named counters
- [ ] `Allow()` returns one of the six stable drop-reason identifiers
- [ ] L1+L2 check is the **first line** of `track()`, `track_batch()`/`trackBatch()`, AND `identify()`
- [ ] L5 check after enrichment, before enqueue
- [ ] Unserializable payloads (`JSON.stringify` throws) are treated as L5 drops at the entry point — never queued or sent
- [ ] `track_batch()`/`trackBatch()` enforces the 2000-event hard cap with an error, and applies L1+L5 per event (drops individuals from the batch, sends survivors)
- [ ] Singleton/init paths (where applicable, e.g. TS `wl.init(...)`) actually rebuild the limiter when `rateLimit` is supplied — silent ignore is a contract violation
- [ ] L6 `Retry-After` parser (delta-seconds + HTTP-date, non-positive → 0, capped at 30s)
- [ ] `WireLogError` / API error type carries parsed `RetryAfter` field
- [ ] Drop callbacks throttled or replaced with `Stats()` for hot paths
- [ ] Test suite covers the mandatory cases above with fake clock
- [ ] README documents the rate limiter (mirror Go README's section)
- [ ] Cross-client docs in this file updated if new defaults are
      proposed

## Cross-doc sync

Changes to default profiles, profile assignments, drop reasons, stats names,
or required layers
MUST be reflected in:

- This doc (`docs/client-sdk-contract.md`)
- All shipping client READMEs (`clients/{go,python,typescript}/README.md` and `tools/cli/README.md`)
- The browser SDK section of `docs/ingestion.md` (if user-visible)
- Any policy interaction documented in `docs/policies.md`
