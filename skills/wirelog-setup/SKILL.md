---
name: wirelog-setup
description: Set up a new WireLog analytics project from scratch
version: 1.0.0
---

# WireLog Setup Skill

Set up a new WireLog analytics project. This skill covers signing in, project setup, and verification.

The reference for your server's version is at `$WIRELOG_HOST/public/llms.txt`.

## Overview

WireLog is headless analytics for AI agents and LLMs. You track events via HTTP, query with a pipe DSL, and get Markdown back. Dashboards stay source-controlled YAML and can optionally sync into the authenticated project's primary dashboard workspace; there is no visual dashboard builder or public sharing layer.

WireLog is self-hosted. Replace `https://wirelog.example.com` below with the server's address, and set `WIRELOG_HOST` to it for the CLI and SDKs.

Each project gets a `pk_` (public) and `sk_` (secret) key.

## Step 1: Sign In

Open `https://wirelog.example.com` and sign in with the administrator password that the server was started with.

## Step 2: Create a Project

### Via Web UI

1. Click "+ Project"
2. Name it (e.g., `my-app-prod`)
3. Copy the `pk_` and `sk_` keys shown. The secret key is shown only once

### Via Admin API

With the instance admin key (`ak_`), created under Instance settings in the web UI:

```bash
curl -X POST https://wirelog.example.com/api/admin/projects \
  -H "X-API-Key: ${WIRELOG_API_KEY}" \
  -H "Content-Type: application/json" \
  -d '{"name":"my-app-prod"}'
```

Response includes `public_key` (pk_) and `secret_key` (sk_). Store the secret key securely -- it's only shown once.

## Step 3: Add Tracking

### Browser (recommended for web apps)

Add the JS SDK to your HTML `<head>`:

```html
<script src="https://wirelog.example.com/public/wirelog.js"
        data-key="pk_YOUR_PUBLIC_KEY"
        data-env="production"></script>
```

This auto-tracks page views, manages device/session IDs, and supports local
`choice()` assignment.

### TypeScript / Node.js

```bash
pnpm add wirelog
```

```typescript
import { wl } from "wirelog";

wl.init({ apiKey: "pk_YOUR_PUBLIC_KEY", host: "https://wirelog.example.com" });
wl.track({ event_type: "test_event", event_properties: { source: "setup-verification" } });
```

### Any Language (HTTP API)

```bash
curl -X POST https://wirelog.example.com/track \
  -H "X-API-Key: ${WIRELOG_API_KEY}" \
  -H "Content-Type: application/json" \
  -d '{"event_type":"test_event","user_id":"setup-test","origin":"server","event_properties":{"source":"setup-verification"}}'
```

The public key (`pk_`) is safe for client-side code: it sends events and sets user profiles, and never reads. Anyone can copy it from a page, so don't base access or billing on what it wrote.

## Step 4: Verify

Query to confirm events are flowing:

```bash
curl -X POST https://wirelog.example.com/query \
  -H "X-API-Key: ${WIRELOG_API_KEY}" \
  -H "Content-Type: application/json" \
  -d '{"q":"* | last 1d | count by event_type"}'
```

You should see your `test_event` (or page views from the JS SDK) in the Markdown table response.

## Step 5: Set Up Identity (Recommended)

When a user logs in or signs up, call identify to bind their device to their user ID:

### With JS SDK

```javascript
wl.identify("alice@example.com", {email: "alice@example.com", plan: "free"});
```

### With TypeScript client

```typescript
wl.identify({ user_id: "alice@example.com", user_properties: { email: "alice@example.com", plan: "free" } });
```

### With HTTP API

```bash
curl -X POST https://wirelog.example.com/identify \
  -H "X-API-Key: ${WIRELOG_API_KEY}" \
  -H "Content-Type: application/json" \
  -d '{
    "user_id": "alice@example.com",
    "device_id": "dev_abc",
    "user_properties": {"email": "alice@example.com", "plan": "free"}
  }'
```

This enables identity-stitched analytics (`distinct_id`) across anonymous and known sessions.

## Key Reference

| Key prefix | Access level | Safe for client-side? |
|---|---|---|
| `pk_` | Send events and set user profiles | Yes |
| `sk_` | Full project access (track + query + admin + dashboards) | No -- server-side only |
| `ak_` | Instance admin (manage projects) | No -- server-side only |
| `aat_` | Scoped access token | Depends on granted scopes |

## What's Next

- Discover your events: `* | last 30d | count by event_type | top 20`
- Build funnels: `funnel signup -> activate -> purchase | last 30d`. Each row counts the users whose furthest step was that `level`
- Track retention: `retention signup | last 90d`
- Segment by company: `* | where user.email_domain = "example.com" | last 30d | count by event_type`
- Geo + attribution analysis: `sessions | where session.utm_source = "google" | last 30d | count by day`
- Choices: use SDK `choice()` for lightweight experiments, then query `choice <key> | results`
- Full query reference: `$WIRELOG_HOST/public/llms.txt`
