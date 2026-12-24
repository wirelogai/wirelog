# WireLog Brand Guide

## Name

**WireLog** -- one word, capital W, capital L. Never "Wire Log", "Wirelog", or "WIRELOG".

Website: [wirelog.ai](https://wirelog.ai). Documentation: [docs.wirelog.ai](https://docs.wirelog.ai).

## Tagline

**Analytics that work while you don't.**

Communicates the core value: autonomous agents running queries, finding insights, and surfacing actions -- all while you're offline. Ties directly to the agent-first architecture.

## Positioning

> Headless analytics for agents and LLMs. Events in, Markdown out.

"Events in, Markdown out" is the technical truth: ingest via `/track`, query returns Markdown for LLM consumption. Immediately differentiates from dashboard-based analytics.

### One-liners (for different contexts)

- **Technical:** "Pipe-based analytics DSL for AI agents. Ingest events, query with pipes, get Markdown back."
- **Elevator:** "Analytics that agents can read. HTTP and pipes first, with source-controlled dashboards when humans need a shared view."

## Audience

Developers who work with AI agents such as Claude Code, Cursor, and Codex, and small teams who want analytics they run themselves.

## What "WireLog" Evokes

```
wire  ->  raw data, network protocol, "on the wire," wiretap
 log  ->  structured events, append-only, the source of truth
wire  +  log  ->  "see exactly what happened, unfiltered"
```

The name implies raw signal, unfiltered. You're looking at what actually happened. This aligns with the product: headless, API-first, Markdown output.

## Visual Identity

### Colors

| Token | Hex | Usage |
|---|---|---|
| `green` | `#00ff88` | Primary accent, text, links, buttons |
| `dim` | `#7a8a7a` | Secondary text, labels, metadata |
| `border` | `#1d2a20` | Borders, dividers |
| `surface` | `#0a0a0a` | Code blocks, inset surfaces |
| `warn` | `#ff6b6b` | Destructive actions, warnings |
| `bg` | `#000000` | Page background |
| `heading` | `#ffffff` | Headings, emphasis |

### Typography

**JetBrains Mono** -- monospace everywhere. Fallback chain: `"JetBrains Mono", "Fira Code", "Courier New", monospace`.

No serif or sans-serif fonts. The entire product is monospace. This signals "developer tool" and matches the terminal aesthetic.

### Aesthetic

Green-on-black terminal. Think htop, Wireshark packet view, Claude Code. The UI should feel like a tool, not a product. No gradients, no illustrations, no stock photos, no rounded corners.

## Voice

- **Terse.** Short sentences. No marketing fluff.
- **Declarative.** State facts, don't persuade. "One container. One password." not "Get started in minutes with our easy setup!"
- **Technical.** Assume the reader knows what curl, pipes, and Markdown are. Don't explain basics.

### Examples

Good: "Analytics that work while you don't."
Bad: "WireLog is a powerful analytics platform that empowers developers to..."

Good: "Backs up to your bucket. Restores from it."
Bad: "Our flexible backup solution scales with your needs."

Good: "Events in. Markdown out."
Bad: "Seamlessly integrate analytics into your AI-powered workflow."

## JS SDK

- File: `wirelog.js` (served from `/public/wirelog.js`)
- Global: `window.wirelog` (full name) and `window.wl` (shorthand, like `ga` for Google Analytics)
- LocalStorage prefix: `wl_`
- Two-character convention matches developer expectations

## Key Prefixes

- `pk_` -- public key (client-safe, ingest only)
- `sk_` -- secret key (server-side, full access)
- `ak_` -- instance admin key (manage projects)
- `aat_` -- access token (scoped programmatic access)

## Session Cookie

`wl_session` -- short, matches the `wl_` convention.

## Keeping This Document Updated

Update when: name changes, visual identity changes, or voice guidelines evolve.
