---
name: wirelog-instrument
description: Add WireLog event tracking and user identification to code
version: 1.0.0
---

# WireLog Instrumentation Skill

Add analytics event tracking and user identification to any application using WireLog. WireLog is self-hosted: replace `https://wirelog.example.com` with the server's address, and set `WIRELOG_HOST` to it for the SDKs.

The reference for your server's version is at `$WIRELOG_HOST/public/llms.txt`.

## Recommended SDKs

Use the official SDKs whenever possible. They handle batching, retries, identity management, and session tracking automatically.

### Browser (JS SDK script tag)

```html
<script src="https://wirelog.example.com/public/wirelog.js"
        data-key="pk_YOUR_PUBLIC_KEY"
        data-env="production"></script>
```

Auto-tracks page views, manages `device_id`/`session_id`, batches events, and sets `clientOriginated: true`.

```javascript
wl.track("button_click", {button: "signup", page: "/pricing"});
wl.identify("alice@example.com", {email: "alice@example.com", plan: "pro"});
wl.choice("landing_h1", [
  {key: "welcome", value: "landing.h1.welcome"},
  {key: "best", value: "landing.h1.best"},
]);
wl.flush();
```

### TypeScript / Node.js

```bash
pnpm add wirelog
```

```typescript
import { wl } from "wirelog";

wl.init({ apiKey: "pk_YOUR_PUBLIC_KEY", host: "https://YOUR_WIRELOG_HOST" });

wl.track({ event_type: "signup", user_id: "u_123", event_properties: { plan: "free" } });
wl.identify({ user_id: "u_123", user_properties: { name: "Alice", plan: "pro" } });
wl.choice("checkout_cta", [
  { key: "start", value: "Start free" },
  { key: "build", value: "Build now" },
]);
```

### Raw HTTP (any language)

If no SDK is available for your language, use the HTTP API directly:

```
POST /track
Header: X-API-Key: <pk_ or sk_ or aat_ with track scope>
Content-Type: application/json
```

## API Keys

- `pk_` (public key): Safe for client-side code. Can ingest events and set profile properties, except those last written with a secret key or token.
- `sk_` (secret key): Full access (query + ingest). Keep server-side only.
- `aat_` (access token): Scoped permissions (`track`, `query`, `admin`).

## What to Track

Choose events that map to your product's key actions. Here are recommended events by use case:

### SaaS / Web App
- `page_view` (auto-tracked by JS SDK)
- `signup`, `login`, `logout`
- `feature_used` with `event_properties.feature` (e.g., "export", "invite", "search")
- `subscription_started`, `subscription_cancelled`, `payment_completed`
- `invite_sent`, `team_member_added` (B2B)

### E-Commerce
- `page_view`, `search`, `item_viewed`, `add_to_cart`, `checkout_started`, `purchase`
- `coupon_applied`, `review_submitted`

### AI Agent / LLM App
- `agent_action` with `event_properties.action` (e.g., "query", "tool_call", "response")
- `agent_error` with `event_properties.error_type`
- `token_usage` with `event_properties.tokens`
- `user_feedback` with `event_properties.rating`

### General Best Practices
- Use `event_properties` for event-specific data (what happened)
- Use `user_properties` / `/identify` for user-level data (who they are)
- Send `device_id` on every event for identity stitching
- Keep event names snake_case and descriptive

## Track Events (HTTP API)

### Single Event

```json
{
  "event_type": "page_view",
  "user_id": "u_123",
  "device_id": "dev_abc",
  "session_id": "sess_xyz",
  "time": "2026-01-15T10:30:00Z",
  "event_properties": {"page": "/pricing", "referrer": "google"},
  "user_properties": {"plan": "pro"},
  "insert_id": "dedup-id-optional"
}
```

Only `event_type` is required. All other fields are optional. `time` defaults to server time, which also replaces a `time` before 2015, more than a day ahead, or, with a public key, more than 30 days old. Import older events with a secret key.

### Batch (up to 2000 events)

```json
{
  "events": [
    {"event_type": "page_view", "user_id": "u_123", "event_properties": {"page": "/home"}},
    {"event_type": "click", "user_id": "u_123", "event_properties": {"button": "signup"}}
  ]
}
```

### Response

```json
{"accepted": 2}
```

Invalid events are silently skipped. `accepted` is the count of valid events.

### Origin Hints

- Browser events: set `clientOriginated: true` (JS SDK does this automatically)
- Server-side events: set `origin: "server"`
- Origin hints improve session attribution and geo enrichment accuracy

### Exposure Events

Choices log exposure through the normal ingest path as `wirelog.exposure`.
Only log exposure when code actually uses the decision.
SDK `choice(...)` helpers log exposure by default; `assignment(..., {expose:
false})` evaluates without logging.

Canonical properties include `environment_key`, `choice_key`, `choice_kind`,
`choice_version`, `variant_key`, `variant_weight`, `randomization_unit`,
`subject_key_hash`, `assignment_id`, `allocation_key`, `reason`, and
`payload_hash`.

For internationalized copy, keep variant `key` stable and translate the
selected `value` after assignment. Configure a stable choice seed/project ID
when assignments must survive API key rotation.

## Identify Users

Bind a `device_id` to a `user_id` and update the user profile. No event is emitted.

```
POST /identify
Header: X-API-Key: <pk_ or sk_ or aat_ with track scope>
Content-Type: application/json
```

```json
{
  "user_id": "alice@example.com",
  "device_id": "dev_abc",
  "user_properties": {"email": "alice@example.com", "plan": "pro"},
  "user_property_ops": {
    "$set": {"plan": "pro"},
    "$set_once": {"signup_source": "ads"},
    "$add": {"login_count": 1},
    "$unset": ["legacy_flag"]
  }
}
```

- `user_id` is required. `device_id` is recommended for identity stitching.
- Response: `{"ok": true}`
- Anyone can read a page's `pk_` key. Send profile properties that matter, such as `email` and `plan`, from the server with an `sk_` or `aat_` key: a public key cannot change them afterwards.

### Recommended Profile Fields

For strong B2B/B2C analysis, send these via `/identify`:

- `email`, `plan`
- B2B: `company_id`, `company`, `account_tier`
- B2C: `acquisition_channel`, `persona`, `country`

## Identity Semantics

- Send `device_id` on every event and identify call.
- Call `/identify` when a user is known (login, signup, account link).
- Stitched identity: `distinct_id = coalesce(user_id, mapped_user_id, device_id)`.
- Pre-identify anonymous events are attributed after the device is identified.
