# Design Principles

How WireLog pages and UI should feel and function.

This document captures the design philosophy. For brand voice, colors, and typography, see [`branding.md`](branding.md).

## Core Principle: Show, Don't Claim

Never tell the reader something is good. Show them and let them conclude it themselves.

- Don't say "our query language is intuitive." Show five query types and let the syntax speak.
- Don't say "agents are better at analysis." Show an agent reasoning across segments, correlating with deploy history, and prescribing action -- in one pass.

Claims invite skepticism. Demonstrations create conviction.

## Terminal Box Pattern

All code/demo content lives in bordered boxes: `border border-terminal-border p-5 overflow-x-auto`.

- Background is page black (no separate surface color for boxes)
- Monospace everything -- no mixed fonts. JetBrains Mono is served from `public/fonts/` with its licence
- Pages load nothing from other sites
- Prompt character `$` in dim, commands in green, output in dim
- Each box is self-contained -- a reader should understand it without context from surrounding boxes

## Dashboard Tooling Pattern

CLI-rendered dashboards use the same terminal system, but as a dense tool surface:

- Black page background, no separate card surface color.
- Square bordered panels, never rounded SaaS cards.
- Monospace labels, controls, tables, chart legends, and editor text.
- Compact toolbar with variables, refresh, and edit controls.
- The first screen is the dashboard itself, not a landing page or feature explainer.
- Charts use green/white/dim/warn accents before adding any extra series colors.
- No gradients, bokeh, illustrations, animation, or marketing copy.

The authenticated web dashboard uses a classic product layout:

- Persistent left sidebar for projects, instance settings, and signing out. The same sidebar appears on every signed-in page.
- The project list is the first page after signing in. Instance settings is one stacked page for the admin key and backups.
- Project pages are individual workspaces. The project root is an entry route: projects without events go to Setup, while active projects go to Dashboards. Dashboards, Explore, Setup, and Settings remain explicit destinations instead of sections in one long document.
- The persistent sidebar keeps project destinations as its primary level. When Dashboards is active, it expands an indented, independently scrolling document rail beneath that destination; the dashboard toolbar also keeps a compact title-adjacent picker. Both controls switch the same inline workspace and never create a second content column or reduce renderer width.
- The renderer occupies the main workspace without framed embed chrome or unrelated controls below it.
- An empty dashboard workspace teaches the shortest authoring path in place: generate YAML, preview it, sync it, and link directly to the guide and token settings. It must not fail into a blank renderer or raw JavaScript error.
- Synced dashboards remain first-party project content. They do not get standalone per-dashboard pages, public links, embeds, or a visual authoring UI.
- Creation flows stay close to the resource they create.
- A new secret is shown once, where it was made, with a copy button and a line saying it cannot be shown again.
- Instance settings stay out of project pages, except the address for browsers: Setup is where its examples need it. It is outlined in the warning color while visitors elsewhere cannot reach it.
- A problem only the operator can fix, such as an untrusted proxy or erasures missing from the bucket, is one plain sentence on Instance settings with what to do.

## Experiment Report Pattern

Experiment reports are terminal documents, not scorecard dashboards:

- Diagnostics appear before lift/winner language.
- Warnings and "do not ship" reasons are first-class rows, not footnotes.
- Result tables use compact Markdown/JSON cards and avoid celebratory color.
- Variant, exposure, conversion, lift, interval, and p-value fields stay visible together.
- A report must not hide failed SRM, sample-size, or missing-outcome diagnostics.

## Color Semantics

Within the terminal aesthetic, color carries meaning:

| Color | Usage |
|---|---|
| `text-white` | Emphasis, headings, numbers |
| `text-terminal-green` | Primary text, positive values, code |
| `text-terminal-dim` | Labels, metadata, comments, HTTP chrome |

## Mobile

- All code blocks get `overflow-x-auto` -- never let code break the layout

## What Not to Do

- No gradients, illustrations, stock photos, or rounded corners
- No animated transitions or scroll effects
- No explanation of basics (the reader knows what curl, pipes, and Markdown are)

## Keeping This Document Updated

Update when: page structure changes, new design patterns emerge, or new pages/views are added.
