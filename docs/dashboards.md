# Dashboards

WireLog dashboards are source-controlled YAML query files. The CLI renders them locally, exports static HTML, or syncs validated copies into the authenticated project page. YAML remains the source of truth; WireLog does not provide a visual builder, public dashboard URLs, embeds, or anonymous sharing.

## Commands

```bash
wl dashboard init --output dashboard.yaml
wl dashboard init --output -
wl dashboard schema --output -
wl dashboard validate --file dashboard.yaml
wl dashboard validate --file - --json
wl dashboard run --file dashboard.yaml --json
wl dashboard run --file dashboard.yaml --var range=7d --format markdown
wl dashboard view --file dashboard.yaml --open
wl dashboard view --file ./dashboards
wl dashboard sync --file dashboard.yaml
wl dashboard sync --file ./dashboards
wl dashboard sync --file dashboard.yaml --host https://wirelog.example.com
wl dashboard delete product-growth
wl dashboard save --file dashboard.yaml --output index.html --mode report
wl dashboard save --file dashboard.yaml --output - --mode report
wl dashboard save --file dashboard.yaml --output index.html --mode interactive --token-env WIRELOG_DASHBOARD_TOKEN
wl dashboard save --file dashboard.yaml --output index.html --mode interactive --token-stdin
```

Stdout is data-only for agent workflows. Diagnostics go to stderr.

`wl dashboard run` executes every non-Markdown card query in one dashboard file and prints structured results. Use `--var name=value` to override dashboard anchor variables.

`wl dashboard view --file <dir>` discovers every `.yaml` and `.yml` dashboard under the directory and renders a sidebar for switching dashboards.
Each dashboard also has a stable local route, such as `/dashboard/usage.yaml`; extensionless routes like `/dashboard/usage` work when the name is unambiguous.

## Project Sync

`wl dashboard sync` sends one YAML file or every `.yaml`/`.yml` file in a directory to the project bound to `WIRELOG_API_KEY`. The request does not accept a project ID, so a credential cannot write into another project.

- Add a stable root `id` such as `product-growth`. If omitted, a file sync derives one from the filename; `--id` overrides one-file syncs.
- Every dashboard belongs to its project. The older `--visibility` flag is still accepted; `personal` and `project` both store a project dashboard.
- Use an `aat_` token with `dashboards` scope, or `sk_`. `pk_` and `ak_` cannot sync. A token with `query` as well can also run and preview the same dashboards.
- The server parses and validates YAML independently, canonicalizes the config, and stores the newest 100 immutable versions. Identical content keeps the current version.
- The server refuses YAML anchors and aliases, fields that are too long, dashboards over 1 MB, and WireLog API keys. A project holds at most 100 dashboards and 10 MB with all their versions; the oldest versions go first.
- `wl dashboard delete <id>` deletes a synced dashboard and all its versions. The YAML file stays.
- A dashboard ID is unique within its project; syncing the same ID again updates that dashboard.
- `/project/{projectID}` is an authenticated entry route. It sends projects without stored events to Setup and active projects to `/project/{projectID}/dashboards`.
- Dashboard selection appears in two first-party controls: an indented, collapsible document list beneath the active Dashboards destination in the project sidebar, and the compact title-adjacent switcher inside the workspace. Both switch inline without narrowing the renderer or creating per-dashboard routes.
- Both controls list every dashboard in the project.
- A project without dashboards shows an authoring path with starter, preview, and sync commands plus links to the dashboard guide, CLI reference, and access tokens.
- Browser queries use the session-authenticated `/api/projects/{projectID}/query` route. The project always comes from the route the administrator opened, never from YAML.

## Creating Dashboards With Agents

- Start with discovery, not guessed event names:
  - `wl query "inspect * | last 30d" --json`
  - `wl query "* | last 30d | count by event_type | top 20" --json`
- Use `wl dashboard schema --output -` when generating YAML.
- Use `wl dashboard validate --file dashboard.yaml` before viewing or exporting.
- Test the queries you write. Run representative `wl query "..." --json` commands while authoring to verify the source, filters, fields, and result shape match the intended card.
- Use `wl dashboard run --file dashboard.yaml --json` before finishing; inspect rows, columns, and zeros/empty results. Fix the query when a card is supposed to have data but returns none.
- Use root `order` values like `10`, `20`, `30` for dashboard directories.
- Use root `timezone` to localize time display.
- Use the built-in `range` date-range control for time windows; use shared variables for segments.
- Use `options.x`, `options.y`, and `options.series` when chart columns are ambiguous.
- Use dashboard-side ratio cards for filtered ratios that are easier to express as two aggregate queries.

## Export Modes

- `report`: default. Runs all card queries once, embeds fixed results, and does not embed any API key or token.
- `interactive`: embeds a query-scoped `aat_` token intentionally. Date ranges and variables stay editable and the browser re-runs `/query`.

Interactive exports reject `pk_`, `sk_`, and `ak_`. Create an `aat_` token with only `query` scope and a short expiration, then pass it via `--token-env` or `--token-stdin`.
When written to a file, interactive exports use owner-only permissions because
the HTML contains the token: `0600` on Unix and a protected current-user DACL
on Windows.

A browser sends such a file's queries with `Origin: null`, which only `"*"` in the project's `allowed_origins` accepts. Otherwise serve the file from an origin in that list.

## YAML Schema

```yaml
version: 1
id: product-growth
title: Product Growth
order: 10
refresh: 60s
timezone: UTC

variables:
  range:
    label: Range
    type: date_range
    default: 30d
  platform:
    label: Platform
    type: select
    default: all
    options:
      - label: All
        value: all
        fragment: ""
      - label: Web
        value: web
        fragment: '| where _platform = "web"'

sections:
  - title: Acquisition
    cards:
      - id: acquisition-trends
        title: Acquisition Trends
        kind: chart
        viz: line
        layout: {w: 8, h: 4}
        queries:
          - name: Signups
            query: signup {{range.stage}} {{platform.fragment}} | count by day
          - name: Activations
            query: activate {{range.stage}} {{platform.fragment}} | count by day

      - id: top-events
        title: Top Events
        kind: table
        viz: table
        layout: {w: 4, h: 4}
        query: '* {{range.stage}} {{platform.fragment}} | count by event_type | top 20'

      - id: activation-rate
        title: Activation Rate
        kind: metric
        viz: number
        layout: {w: 4, h: 2}
        query: formula count(activate) / count(signup) {{platform.fragment}} {{range.stage}}
```

## Directory Sidebar Ordering

- Add `order: 10` at the dashboard root to control sidebar order when `wl dashboard view --file ./dashboards` loads a directory.
- Dashboards with `order > 0` appear first, sorted ascending.
- Dashboards without `order` fall back to filename/id sorting after ordered dashboards.
- Leave gaps like `10`, `20`, `30` so agents can insert new dashboards without renumbering the whole directory.
- Direct URLs use `/dashboard/<id>`, where `<id>` is the relative file path from the dashboard directory.

## Variables

Variables are dashboard-level anchors. Cards opt in by referencing them in query templates:

- `{{range.stage}}` inserts the built-in date-range stage, such as `| last 30d` or `| from 2026-04-01 to 2026-05-01`.
- `{{range}}` inserts the raw built-in range value for backwards-compatible templates like `| last {{range}}`.
- `{{platform.fragment}}` inserts the selected option fragment.
- Dashboards that do not define `variables.range` automatically get a `date_range` control with presets for 7 days, 30 days, 90 days, this month, last month, and custom start/end dates.
- A custom range value is encoded as `custom:YYYY-MM-DD..YYYY-MM-DD` and renders as `| from YYYY-MM-DD to YYYY-MM-DD`.
- `select` variables are whitelist-only.
- `input` variables are submit-only and validated before query rendering.

Fragments are author-controlled YAML, not viewer text. Keep fragments small, usually empty or a single `| where ...` stage.

User lookup dashboards should use `type: input` with named fragments. Exact emails render as equality filters; `*@domain.com` renders as a domain equality filter, not a regex:

```yaml
variables:
  subject:
    label: User
    type: input
    input: email
    required: true
    submit: true
    placeholder: "email or *@domain.com"
    allow_domain_wildcard: true
    fragments:
      events:
        exact_field: user.email
        domain_field: user.email_domain
      users:
        exact_field: email
        domain_field: email_domain
```

Cards then choose the fragment for their source:

```yaml
query: '* {{subject.events_fragment}} {{range.stage}} | list | limit 100'
query: 'users {{subject.users_fragment}} | list'
```

Dynamic dropdown variables can load options from WireLog data. Static options are preserved first; dynamic options are sorted by ASCII value:

```yaml
variables:
  country:
    label: Country
    type: select
    default: all
    options:
      - label: All
        value: all
        fragment: ""
    query: '* | last 30d | count by _country | top 25'
    value_column: _country
    label_column: _country
    fragment_template: '| where _country = "{{value}}"'
```

## Cards

Supported card kinds:

- `metric`
- `chart`
- `table`
- `events`
- `funnel`
- `retention`
- `journey`
- `sessions`
- `lifecycle`
- `stickiness`
- `users`
- `inspect`
- `markdown`

Supported visualizations:

- `number`
- `line`
- `area`
- `bar`
- `pie`
- `table`
- `event-stream`
- `funnel`
- `retention-grid`
- `path`
- `lifecycle`
- `histogram`
- `json`
- `markdown`

A `funnel` visualization of a `funnel` query draws how many users reached at least each step, named by the step's event. The query itself answers with each user's furthest step, which a `table` shows. With `by`, every step has a bar for each group: the 8 largest, and the others together.

Cards define either `query` or `queries`, not both. Use `queries` for overlays and explicit comparisons.

Chart cards can pin column bindings when inference would be ambiguous:

```yaml
options:
  x: day
  y: value
  series: _browser
```

Line, area, and bar charts render time bucket columns (`hour`, `day`, `week`, `month`, date/time fields) on chronological axes. Multi-series time charts are aligned to one shared bucket domain; missing buckets render as gaps instead of connecting across absent data. Line and area charts keep the active time bucket live, draw the final segment as dashed, and mark its tooltip `partial` so current data stays visible without implying a complete-period comparison. For grouped time queries, set `options.x`, `options.y`, and `options.series` explicitly when the result has more than one non-metric column.

Local dashboards start the first two visible cards immediately, then start the next card in layout order whenever one finishes. Each card paints independently. The local server runs at most two queries at once, as many as a server runs for one project, coalesces identical in-flight queries, and keeps a short, refresh-aware result cache. Manual refresh bypasses older cached results while preserving deduplication within that refresh. Interactive exports retain bounded multi-card requests, and synced project dashboards load two cards at a time in visual order. Cards that enter the viewport use a short 400 ms settle delay so scrolling does not trigger throwaway work. When a required input is empty, the dashboard and its cards prompt for that input; scroll-to-load copy appears only after required inputs are ready. Query rate limits are surfaced immediately; the dashboard never hides them behind automatic retry sleeps.

Cards can also compute a dashboard-side ratio from two normal aggregate queries:

```yaml
options: {calculate: ratio, x: day, y: value}
queries:
  - name: Purchases
    query: purchase {{range.stage}} | count by day
  - name: Signups
    query: signup {{range.stage}} | count by day
```

Formula JSON hides internal formula terms (`m0`, `m1`, etc.) and exposes the result as `value`. Newer WireLog APIs also support `where` filters in formula queries.

## Choice Reports

Choice dashboards should be diagnostic-first and use normal query cards:

```yaml
cards:
  - title: Results
    type: markdown
    query: choice landing_h1 | results signup | window 7d | unit user_id
  - title: Variants
    type: json
    query: choice landing_h1 | last 7d | count by variant_key
```

Use made-up, general event and choice names in examples.

## Local View Security

`wl dashboard view`:

- binds to `127.0.0.1`
- prints an address with a random token for this run; the page and the local API refuse requests without it, so other users of the computer cannot run your queries
- refuses to be shown inside another page
- validates `Host`, `Origin`, and `Referer`
- keeps the configured WireLog API key server-side
- writes `dashboard.yaml` atomically with an etag check

## Design

The dashboard UI follows the WireLog terminal style:

- black background
- monospace everywhere
- green/white/dim text
- square borders
- no gradients
- no rounded SaaS cards
- no marketing copy

The first screen is the dashboard, not a landing page.
