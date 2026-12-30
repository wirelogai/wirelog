# WireLog

Headless, API-first, self-hosted analytics platform for LLMs and AI agents. One container holds everything, and backs itself up to a bucket. Events are ingested via HTTP, stored in ClickHouse, and queried with a custom pipe-based DSL. Results are returned as Markdown (for LLM consumption) or JSON.

## Commands

- `docker compose up -d` -- start a separate ClickHouse for development
- `go run ./cmd/wirelog` -- start the dev server; copy `.env.example` to `.env` first
- `cd tools/cli && go run . dashboard init --output -` -- print an agent-friendly dashboard YAML starter
- `cd tools/cli && go run . dashboard sync --file dashboard.yaml` -- sync YAML into the credential's project page
- `scripts/check-all.sh [part...]` -- test and lint everything, or the parts `guards`, `server`, `lint`, `clients`, `cli`, `docs`, `vulnerabilities`, `container`; CI runs the same parts
- `scripts/test-runtime.sh [go test arguments]` -- every server test in a container with its own ClickHouse and object store; needs only Docker
- `scripts/e2e-container.sh [scenario...]` -- build the image and run whole-container scenarios: backup, restore, kills, two containers on one bucket
- `scripts/mirror-public.sh` -- check the release copies of the SDKs, CLI, docs, skills and examples; publishing needs `--push --approve <sha256>` and a maintainer's decision
- `scripts/notices.py` -- rewrite `THIRD_PARTY_NOTICES.txt` after a dependency changes
- `go test ./...` -- run all tests against the ClickHouse in `TEST_CLICKHOUSE_URL`
- `scripts/tailwind.sh` -- rebuild `public/tailwind.css` from `internal/views/tailwind.css` (downloads a fixed version of its tool the first time)
- `scripts/tailwind.sh watch` -- rebuild on file changes during development
- `docker build -t wirelog .` -- build the image; see `docs/deployment.md`
- `golangci-lint run ./...` -- lint (strict config in `.golangci.yml`)
- `golangci-lint run --fix ./...` -- lint and auto-fix where possible
- `scripts/check-all.sh vulnerabilities` -- run `govulncheck` on every Go module; CI also runs it weekly

## Architecture

- **Dual-database**: SQLite (`wirelog.db`: projects, keys, tokens, policies, dashboards) + ClickHouse (high-volume events)
- **Entry point**: `cmd/wirelog/` -- `supervisor.go` locks the data directory, compares it with the bucket, starts ClickHouse, restores if the disk is empty, serves, and stops in order; `front.go` answers until that is done. With `CLICKHOUSE_URL` it uses that server and makes no backups
- **Built-in ClickHouse**: `internal/chserver/` -- runs ClickHouse as a child process with a loopback port, random passwords, a memory limit, and a read-only query user
- **Instance**: `internal/instance/` -- the data directory's identity and lock, the start-up decision table (`decide.go`), and free disk space
- **Backups**: `internal/backup/` -- bucket lease, full and differential backups, retention, restore, and erasure records
- **Write gate**: `internal/gate/` -- inserts and deletions in ClickHouse pass it, and a backup holds it for a moment. Every new write path must use it
- **Secrets**: `internal/secret/` -- reads secrets and keeps them out of the log
- **Assembly**: `internal/app/` -- `app.New(ctx, Options)` connects, migrates, and returns an `http.Handler`; `Close(ctx)` drains the event buffer; `routes.go` lists every route, and `intake.go` those that port 3001 shows to the internet
- **Settings**: `internal/config/` -- environment variables; secrets also accept a `_FILE` form
- **Handlers**: `internal/handler/` -- track, identify, query, sign-in, pages, projects, keys, tokens, policies, dashboards, GDPR
- **Services**: `internal/service/` -- projects, keys, tokens, dashboards, usage, erasure, event enrichment and storage
- **Sign-in**: `internal/auth/` -- one administrator password and signed session cookies
- **Query engine**: `internal/query/` -- hand-written recursive descent parser + ClickHouse SQL compiler; runs on a separate read-only ClickHouse connection
- **Policies**: `internal/policy/` -- code defaults -> instance-wide -> project limits and switches
- **Rate limiting**: `internal/ratelimit/` -- bounded in-memory counters
- **Event buffering**: `internal/buffer/` -- generic `FlushBuffer[T]` batches events before ClickHouse insertion
- **Middleware**: `internal/middleware/` -- key auth, session auth, client address resolution, origin checks, rate limiting
- **Project dashboards**: `internal/service/dashboards.go` + `internal/handler/dashboards.go` + `public/dashboard.js` -- versioned YAML sync rendered in the authenticated dashboard workspace, with an indented sidebar document rail and title-adjacent switcher; the project root sends empty projects to Setup and active projects to Dashboards
- **LLM output**: `internal/llmformat/` -- formats query results as Markdown tables or JSON
- **Retention**: `internal/retention/` -- hourly event cleanup and retry of interrupted erasures
- **Databases**: `internal/db/` -- opens SQLite; embedded SQL migrations for both databases; `db.Param`, which every ClickHouse query parameter must go through
- **Web UI**: `internal/views/` -- Go `html/template` with embedded templates
- **CSS**: `internal/views/tailwind.css` -- Tailwind v4 input; built to `public/tailwind.css` via standalone CLI (`scripts/tailwind.sh`)
- **JS SDK**: `public/wirelog.js` -- lightweight browser tracking SDK (`window.wirelog` / `window.wl`); served at `/wirelog.js`; sends to where it was loaded from, path included, unless `data-host` is set
- **Clients**: `clients/` -- Go, Python, and TypeScript SDKs; copied to `wirelog-*` repositories for releases
- **CLI**: `tools/cli/` -- `wl`, for query, track, identify, inspect, project management, GDPR; Cobra + lipgloss; copied to `wirelog-cli` for GoReleaser + Homebrew (`wirelogai/tap/wl`)
- **Docs/skills/examples**: `docs-site/`, `skills/`, and `examples/` -- copied to their own repositories

## Key Abstractions

| Concept | Location | Notes |
|---|---|---|
| `EnrichedEvent` | `internal/service/enrichment.go` | Core event struct written to ClickHouse |
| `TrackRequest` / `TrackEvent` | `internal/service/enrichment.go` | Inbound event schema (single or batch) |
| `IdentityService` / `IdentifyCommand` | `internal/service/identity.go` | Device-to-user mapping, and merging identify calls and events into user profiles. A public key cannot change what a secret key wrote |
| `Query` (AST) | `internal/query/ast.go` | Parsed query representation |
| `CompiledQuery` | `internal/query/compiler.go` | SQL + params + mode |
| `Policy` / `CompiledPolicy` | `internal/policy/policy.go` | Rate limits, size limits, feature flags |
| `FlushBuffer[T]` | `internal/buffer/buffer.go` | Generic batching buffer with flush-on-size/interval |
| API key types | `internal/service/keys.go` | `pk_` (public), `sk_` (secret), `ak_` (instance admin), `aat_` (access token) |
| `ErasureService` / `Erasure` | `internal/service/erasure.go` | Recorded user erasures, and the steps to repeat after a restore |

## Docs

| Document | Contents | When to read |
|---|---|---|
| [`docs/query-language.md`](docs/query-language.md) | DSL syntax, fields, operators, aggregations | Working on query parsing, compilation, or LLM output |
| [`docs/b2b-b2c-playbook.md`](docs/b2b-b2c-playbook.md) | Analyst/BizOps query recipes for user/domain segmentation | Improving query examples, LLM prompts, or GTM analytics workflows |
| [`docs/api.md`](docs/api.md) | All HTTP endpoints, request/response shapes | Adding/modifying API endpoints or handlers |
| [`docs/dashboards.md`](docs/dashboards.md) | CLI YAML dashboards, report/interactive exports, agent authoring | Adding/modifying dashboard schema, CLI dashboard commands, or dashboard rendering |
| [`docs/auth.md`](docs/auth.md) | Key types, scopes, administrator sign-in, trusted proxies | Changing authentication, authorization, or token logic |
| [`docs/data-model.md`](docs/data-model.md) | SQLite + ClickHouse schemas, migrations | Modifying database tables, adding migrations |
| [`docs/policies.md`](docs/policies.md) | Policy resolution, rate limits, defaults | Changing rate limits, adding policy fields, modifying enforcement |
| [`docs/ingestion.md`](docs/ingestion.md) | Track endpoint, enrichment, buffering, validation | Modifying event ingestion pipeline or enrichment |
| [`docs/deployment.md`](docs/deployment.md) | Running WireLog: quick start, settings, reverse proxies, backups, restoring, refusal messages, local development | Changing configuration, deployment, or infrastructure |
| [`docs/branding.md`](docs/branding.md) | Name, voice, visual system | Changing the name, taglines, visual identity, or wording |
| [`docs/design.md`](docs/design.md) | Design principles, UI patterns | Adding pages, modifying UI components |
| [`docs/soul.md`](docs/soul.md) | Non-negotiable product, engineering, and ops invariants | Changing architecture, testing strategy, performance posture, or operational complexity |
| [`docs/ingest-query-principles.md`](docs/ingest-query-principles.md) | Product decisions for permissive ingest + forgiving queries | Changing property typing, normalization, or numeric query semantics |
| [`docs/distribution.md`](docs/distribution.md) | Release copies, and which files change together | Working on client libraries, agent skills, or the docs site |
| [`docs/client-sdk-contract.md`](docs/client-sdk-contract.md) | Required defenses, defaults, surface, and testability for every client SDK | Adding a new client SDK port (Swift, Kotlin, Ruby, Rust, …) or changing rate-limit defaults / drop reasons / stats fields |
| [`docs/publishing.md`](docs/publishing.md) | Steps for releasing each package | Releasing a new version of an SDK, the CLI, the docs, the skills, or the examples |

**Query Language:** If you are doing ANY work related to the query DSL, parsing, compilation, or analytics output, you MUST read [`docs/query-language.md`](docs/query-language.md) first. Keep it up to date when making query changes.

**Query/Docs Sync Requirement:** When query language behavior changes (syntax, parser acceptance, compiler semantics, result schema, examples), you MUST update all three surfaces in the same change set:
- Main repo docs: [`docs/query-language.md`](docs/query-language.md) and any affected API/ingestion docs
- Docs site source: `docs-site/src/content/docs/query-language/*` and related guides/agent pages
- Skills source: `skills/wirelog/SKILL.md`

Current DSL highlights that must stay in sync with compiler/docs/tests:
- Sources include `lifecycle <event>` and `stickiness <event>`.
- Funnel supports `exclude <event>[, ...]` with between-step semantics.
- Nested parenthesized boolean groups are supported in `where`.
- `session.*` fields are queryable (session attribution/landing/exit/duration/event_count + language/geo/origin).
- `user_last_session.*` fields are queryable on identity-backed sources for latest stitched-session filtering.
- `paths` supports configurable `window`.
- `inspect` source for event/property discovery: `inspect *` (overview) and `inspect <event>` (property detail).

**Analyst Query Recipes:** If you are improving analyst/LLM examples, GTM reporting flows, or user/domain segmentation guidance, read [`docs/b2b-b2c-playbook.md`](docs/b2b-b2c-playbook.md) and keep it aligned with current query/compiler behavior.

**Dashboard Authoring:** If you are adding or changing CLI dashboard behavior, examples, or agent instructions, read [`docs/dashboards.md`](docs/dashboards.md) and [`docs/design.md`](docs/design.md) first. In examples, use made-up, general event names like `signup`, `purchase`, and `page_view`.

**Dashboard/Docs Sync Requirement:** When dashboard schema, CLI behavior, frontend behavior, examples, or agent authoring guidance changes, update every affected surface in the same change set:
- Main repo docs: [`docs/dashboards.md`](docs/dashboards.md) plus [`docs/api.md`](docs/api.md), [`docs/auth.md`](docs/auth.md), or [`docs/data-model.md`](docs/data-model.md) when sync/storage/auth changes
- CLI docs: `tools/cli/README.md`
- Docs site source: `docs-site/src/content/docs/reference/dashboards.mdx` and affected API/CLI references
- LLM source text: `docs-site/src/llm-instructions.md`, with its copy `public/llms.txt`
- Skills source: `skills/wirelog/SKILL.md`

**Event Discovery for LLMs:** Before filtering on specific events, use `inspect` for schema-aware discovery:
- Event overview with properties: ``inspect * | last 30d``
- Single event detail: ``inspect signup | last 7d``
- Lightweight event counts: ``* | last 30d | count by event_type | top 20``

**Authentication:** If you are doing ANY work related to API keys, access tokens, sign-in, sessions, or scopes, you MUST read [`docs/auth.md`](docs/auth.md) first. Keep it up to date when making auth changes.

**Policies:** If you are doing ANY work related to rate limiting, usage policies, IP blocking, or feature flags, you MUST read [`docs/policies.md`](docs/policies.md) first. Keep it up to date when making policy changes.

**Data Model:** If you are adding or modifying database tables, columns, or migrations, you MUST read [`docs/data-model.md`](docs/data-model.md) first. Keep it up to date when making schema changes.

**Branding:** If you are doing ANY work related to the product name, taglines, UI copy, or visual identity, you MUST read [`docs/branding.md`](docs/branding.md) first. Keep it up to date when making brand changes.

**Design:** If you are doing ANY work related to UI layout, page structure, or visual patterns, you MUST read [`docs/design.md`](docs/design.md) first. Keep it up to date when making design changes.

**Project Soul:** If you are doing ANY work related to architecture, testing strategy, performance, reliability, or operational complexity, you MUST read [`docs/soul.md`](docs/soul.md) first. Keep it up to date when making these changes.

**Distribution:** If you are doing ANY work related to client libraries, agent skills, or the documentation site, you MUST read [`docs/distribution.md`](docs/distribution.md) first. Work in `clients/`, `tools/cli/`, `docs-site/`, `skills/`, and `examples/`; their own repositories are release copies.

**Client SDK Contract:** If you are porting WireLog to a new language (Swift, Kotlin, Ruby, Rust, …) or changing per-instance rate-limit defaults / drop reasons / stats field names in any client SDK, you MUST read [`docs/client-sdk-contract.md`](docs/client-sdk-contract.md) first. The contract is normative: defaults and identifiers are uniform across every client. Update the contract doc whenever you change a default, add a new mandatory layer, or rename a public field, and propagate the change to every shipping client SDK in the same change set.

**Publishing:** A published version can't be taken back. Never push, tag, or publish without a maintainer's yes for that version, given in the conversation. Follow [`docs/publishing.md`](docs/publishing.md), and update it in the same commit when a step changes.

## Linting

This project uses golangci-lint v2 with a strict configuration (`default: all` in `.golangci.yml`). The codebase MUST pass lint with zero issues at all times.

**You MUST run `golangci-lint run ./...` after making any code changes.** Do not consider a task complete until lint passes clean. If lint fails, fix all issues before moving on. This applies to every change — new features, bug fixes, refactors, test changes, everything.

- `golangci-lint run ./...` -- run full lint (must show 0 issues)
- `golangci-lint run --fix ./...` -- auto-fix where possible (review changes after)
- `golangci-lint run ./path/to/package/...` -- lint a single package (useful during development)

Common lint rules to be aware of:
- **noinlineerr**: Use `err := foo()` + `if err != nil` instead of `if err := foo(); err != nil`
- **httpNoBody**: Use `http.NoBody` instead of `nil` as request body in tests
- **float-compare**: Use `assert.InDelta` instead of `assert.Equal` for float comparisons
- **revive/exported**: All exported types and functions need doc comments
- **wrapcheck**: Wrap errors from external packages with `fmt.Errorf("context: %w", err)`
- **err113**: Use sentinel errors (`var ErrFoo = errors.New(...)`) instead of inline `errors.New`/`fmt.Errorf` without wrapping

When adding `//nolint` directives, always include a justification: `//nolint:lintername // reason`

## Testing

**Integration tests are mandatory.** Unit tests alone are not sufficient — the `tests/` package contains end-to-end integration tests that exercise real SQLite and ClickHouse. These are the tests that matter.

**You MUST run integration tests after making any code changes.** Do not consider a task complete until the full test suite passes against real databases. If Docker is not available, stop and ask for it to be started.

### Running integration tests

1. Start ClickHouse: `docker compose up -d`
2. Run the full suite: `go test -count=1 ./...`
3. All packages must pass, including `wirelog/tests` (the integration package)

- `go test -count=1 ./...` -- full test suite against real databases (preferred)
- `scripts/test-runtime.sh` -- the same tests on the ClickHouse that WireLog itself starts, with its real settings and users; also the backup tests, which need an object store
- `go test -count=1 -v ./tests/...` -- integration tests only, verbose

### What the integration tests cover

The `tests/` package runs real HTTP requests against the full application stack: track events, flush to ClickHouse, query back with the DSL, verify results. This tests the entire pipeline: handler → enrichment → buffer → ClickHouse insert → query parser → compiler → SQL execution → LLM/JSON formatting.

### What the container scenarios cover

`scripts/e2e-container.sh` runs the real image, for what only a container can prove: a lost disk through the public API, kills during backup and restore, two containers on one bucket, a full disk, and where secrets go. `cmd/wirelog/runtime_test.go` covers start-up decisions, damaged disks, stops, and outages with a whole server inside a Go test. Run both after changes to `cmd/wirelog`, `internal/{backup,chserver,db,gate,instance}`, or the `Dockerfile`. Files with the `runtimetest` build tag add crash points and two `/test/` routes to test images only.

### Do NOT skip integration tests

Running `ALLOW_INTEGRATION_TEST_SKIP=1 go test ./...` skips the integration tests when databases are unavailable. **This is only acceptable for running unit tests in isolation during rapid iteration.** It is never acceptable as a final validation — always finish with a full integration run.

## Keeping This Document Updated

This document should evolve with the codebase. When making significant changes, consider whether this doc needs updates.

The code is ground truth. If you find any inconsistencies, update this document.
