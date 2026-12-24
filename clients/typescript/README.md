# wirelog

[WireLog](https://wirelog.ai) analytics client for Node.js and browsers. **Zero runtime dependencies** — uses native `fetch` and Web Crypto.

> **Release copy:** This repository is copied from [`clients/typescript`](https://github.com/wirelogai/wirelog/tree/main/clients/typescript) in the WireLog repository. Please open issues and pull requests there.

> Headless alternative to PostHog, Amplitude, and Mixpanel — designed for agents instead of dashboards.

## Install

```bash
pnpm add wirelog
```

## Quick Start

```typescript
import { wl } from "wirelog";

wl.init({ apiKey: "pk_your_public_key", host: "https://wirelog.example.com" });

// Track an event (non-blocking, batched automatically)
wl.track({ event_type: "signup", user_id: "u_123", event_properties: { plan: "free" } });

// Identify a user (bind device → user, set profile)
wl.identify({ user_id: "alice@example.com", user_properties: { plan: "pro" } });

// All subsequent track() calls include user_id automatically
wl.track({ event_type: "checkout", event_properties: { amount: 42 } });

// Flush remaining events on shutdown (Node.js)
await wl.close();
```

## Choices

The TypeScript SDK supports synchronous client-side choices. Choices are
declared in application code, require an explicit assignment unit, and record
exposure through the same buffered `track()` queue and rate limiter.

```typescript
import { WireLog } from "wirelog";

const wl = new WireLog({
  apiKey: "pk_...",
  host: "https://wirelog.example.com",
  environment: "production",
  choiceSeed: "proj_...", // stable seed so API key rotation does not rebucket
});
await wl.identify({ user_id: "u_123" });

const headline = wl.choice("landing_h1", [
  { key: "welcome", value: "landing.h1.welcome" },
  { key: "best", value: "landing.h1.best" },
]);

const assignment = wl.assignment("landing_h1", [
  { key: "welcome", value: "Welcome to our site", weight: 40 },
  { key: "best", value: "The best site in the world", weight: 60 },
]);

console.log(headline, assignment.variant_key);
```

Call `wl.visitor()` before `choice()` for anonymous device-level tests. Pass
`{ expose: false }` to `assignment()` when you need a dry-run decision.
For internationalization, keep variant `key` stable and use `value` for the
translation key or localized payload. `choice_version` ignores `value`, so copy
changes do not rebucket users while keys and weights are unchanged.

## Design Principles

This client is designed to **never break your application**:

- **Non-blocking**: `track()` buffers events and returns immediately — no HTTP calls on the hot path
- **Automatic batching**: Events are sent in batches (10 per batch or every 2 seconds) in both Node.js and browsers
- **Bounded memory**: Queue capped at 500 events — oldest events are dropped when full
- **Retry with backoff**: Transient failures (429, 5xx, network) are retried up to 3 times
- **`identify()` never throws**: A failure gives `{ ok: false }` and goes to `onError`
- **Bounded waiting**: A request ends after 30 seconds, a query after 60
- **Your key stays with your server**: Redirects are never followed; one is an error that asks for the final address
- **Graceful shutdown**: `close()` flushes remaining events (Node.js); page lifecycle hooks handle browsers

## Node.js Buffering

`track()` buffers events in both Node.js and browsers:
- Flushes on every 10 queued events or every 2 seconds
- Retries transient failures (429, 5xx, network) with exponential backoff (up to 3 retries)
- Queue is capped at 500 events (oldest events are dropped first)
- Call `close()` before process exit to flush remaining events

`trackBatch()` always sends immediately as one request (up to 2000 events).

## Browser Delivery

In browsers, the same buffering applies with additional lifecycle hooks:
- Flushes on `visibilitychange` (hidden) and `pagehide` using `fetch(..., { keepalive: true })`
- Auto-manages `device_id`, `session_id`, and `user_id` via localStorage/sessionStorage
- Shares identity with the `wirelog.js` script tag (`wl_did`, `wl_uid` keys): signing out in one signs out the other, and an `optOut()` in the script tag stops both
- Auto-injects `url`, `language`, `timezone` into `event_properties`
- Auto-captures UTM attribution (`utm_*`, `gclid`, `fbclid`)

## Configuration

```typescript
import { WireLog } from "wirelog";

const client = new WireLog({
  apiKey: "sk_...",         // Falls back to WIRELOG_API_KEY env var (Node.js)
  host: "https://...",      // Required: your server. Falls back to WIRELOG_HOST env var (Node.js)
  onError: (err) => {       // Background error callback (Node.js)
    console.error(err);
  },
  disabled: false,          // true = track() is a no-op
  environment: "production", // SDK config environment
});

// Use the client
await client.track({ event_type: "test" });
await client.close();
```

## API

### `wl.init(config)`

Initialize the singleton with your API key and WireLog server. Call once at app startup. Throws when there is no host.

### `wl.track(event)`

Track a single event. Buffered in both Node.js and browsers — returns `{ accepted: 1, buffered: true }` immediately.

### `wl.trackBatch(events)`

Track multiple events in one request (up to 2000). Sends immediately, and throws `WireLogError` when the request fails.

### `wl.flush()`

Flush buffered events immediately. Blocks until the current queue is drained.

### `wl.close()`

Flush remaining events and stop the client. Failed requests are tried again, but after 10 seconds `close()` gives up, tells `onError` how many events were not sent, and resolves. Nothing is sent after that, and `track()` calls are silently dropped. Idempotent.

### `wl.query(q, opts?)`

Run a pipe DSL query. Options: `format` (`"llm"`, `"json"`, `"csv"`), `limit`, `offset`. Throws when the query fails.

### `wl.identify(params)`

Bind a device to a user and/or set profile properties. Supports `user_property_ops` (`$set`, `$set_once`, `$add`, `$unset`).

Never throws. When it fails it returns `{ ok: false }` and calls `onError`. Later events and choices belong to the user either way.

### `wl.visitor()`

Explicitly select the current anonymous device as the assignment unit for
`choice()`.

### `wl.choice(key, variants, opts?)`

Synchronously return a selected value and enqueue `wirelog.exposure`
asynchronously. Requires `identify()`, `visitor()`, or `opts.subject`.

### `wl.assignment(key, variants, opts?)`

Return the full local assignment packet, including `variant_key`,
`assignment_id`, and `subject_key_hash`.
Choice options include `subject`, `unit`, `seed`/`choiceSeed`, `version`,
`salt`, `weights`, `allocation`, `fallback`, `expose`, and `environment`.

### `wl.choiceAsync(key, variants, opts?)`

Promise-style wrapper around `choice()` for async call sites.

### `wl.expose(assignment, subject)` / `wl.choiceStats()`

Log a previously returned choice assignment and inspect exposure counters.

### `wl.reset()`

Clear identity state (browser only). Generates a new device ID and clears the stored user.

### `wl.deviceId` / `wl.userId`

Read-only accessors for the current browser identity. Returns `null` in Node.

## Zero Runtime Dependencies

This library uses only the native `fetch` and Web Crypto APIs. No `axios`, no `node-fetch`, no `got`. Works in Node 18+ and all modern browsers.

## Learn More

- [WireLog](https://wirelog.ai) — headless analytics for agents and LLMs
- [Coming from PostHog, Amplitude, or Mixpanel](https://docs.wirelog.ai/guides/migration/)
- [Query language docs](https://docs.wirelog.ai/query-language/overview/)
- [API reference](https://docs.wirelog.ai/reference/api/)
