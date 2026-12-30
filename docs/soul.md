# Project Soul

This document defines the non-negotiables that keep WireLog coherent as a product and codebase.

Use this as a guardrail for architectural and product decisions. If a change conflicts with this document, either redesign the change or explicitly update this document with rationale.

## Non-Negotiables

### Tone and Branding

- Product name is **WireLog** (exact casing).
- Voice is terse, declarative, technical, and anti-fluff.
- Show, do not claim: prefer demos, numbers, and behavior over adjectives.
- Keep language and visuals aligned with [`branding.md`](branding.md) and [`design.md`](design.md).

### Product Shape

- Stay headless and API-first.
- Core loop remains: events in via HTTP, queries out in agent-friendly formats.
- Do not drift into dashboard-first architecture or UI-heavy product direction.
- Preserve the terminal/tooling feel over generic SaaS styling.
- Dashboards remain source-controlled tooling: YAML is authored outside the web app and rendered locally, exported, or synced into an authenticated project workspace. No visual builder, public dashboard route, embed, or anonymous sharing surface; synced dashboards do not replace the query-first product loop.
- Choices must stay lightweight: code declares variants, deterministic decisions happen locally, exposure events go back through ingest, and results come back as JSON or diagnostics-first Markdown.
- Choice output must never imply a winner without showing diagnostics, caveats, sample status, and the statistical method.

### Testing Standard

- Do not ship behavior changes with mock-only coverage.
- Cover critical behavior with production-like tests:
  - request -> router -> middleware -> handler -> database (when persistence/queries matter)
  - real SQLite and ClickHouse for integration paths that depend on SQL semantics
  - the real container for start-up, backup, restore, and shutdown
- Keep unit tests for pure logic and edge cases, but treat them as complementary.
- Add regression tests for bugs in the highest-fidelity layer that can reproduce the issue.
- Run `scripts/check-all.sh`, or the parts a change touches, before finalizing it.

### Performance and Scalability

- Keep ingest and query hot paths fast and simple.
- Avoid per-event network round trips or unbounded work in request paths.
- Prefer batching, bounded memory, explicit limits, and defensive timeouts.
- Any change with non-trivial runtime impact must include a performance check (benchmark, load test, or measured before/after query timing).
- Keep `FINAL` correctness for replacing tables. Concrete event queries may disable skip indexes under `FINAL` because `(project_id, event_type, time)` provides primary-key pruning; wildcard queries must retain skip indexes. Benchmark both shapes before changing this rule.
- Interactive query tools must surface rate limits immediately rather than hiding them behind long retry sleeps.

### Team-of-One Operability

- WireLog is self-hosted. There is no hosted service, and no feature may need one.
- One container, one volume, one bucket. It runs next to a small product on the same machine, with 512 MB to 2 GB of memory.
- Settings fit in one short table. A working instance needs a password and a bucket.
- New infrastructure dependencies require clear justification and operating cost trade-offs.
- Prefer boring, observable, recoverable systems over clever distributed complexity.
- Server, SDKs, CLI, docs, skills, and examples stay in this repository, so that one change updates all of them. Their own repositories are release copies, never a second place of development.

### Reliability and Safety

- Preserve API and query-language compatibility unless intentionally versioned.
- Keep migrations idempotent and safe for repeated deploys.
- Enforce auth, policy, and limits consistently across code paths.
- Do not accept silent data corruption; failures should be explicit and diagnosable.
- Never guess between two copies of the data. When the disk and the bucket disagree, stop, change nothing, and say what to do.
- An empty disk plus the bucket gives the instance back, without another step.
- Every write to ClickHouse passes the gate in `internal/gate`, so that a backup holds all tables as of one moment.
- An erased user stays erased, whichever backup is restored.
- Everybody has a site's public key. Whatever they send with it, others' events are stored, others' limits are untouched, and what a secret key wrote stays.
- The bucket being away stops backups, never ingest or queries.
- A backup holds everything accepted before it was asked for, or it fails.
- An answer that says an event or erasure is stored is only given while that is true, also during a stop.

### Documentation Discipline

- Docs are part of the product contract.
- When behavior changes, update the relevant docs in the same change.
- If docs and code conflict, fix the docs immediately.

## Change Checklist

Before merging, confirm:

- Does this keep WireLog headless, API-first, and agent-friendly?
- Does this preserve the WireLog tone and brand consistency?
- Are tests high-fidelity enough to catch production failures?
- Does this preserve or improve hot-path performance?
- Is this operable by a team of one without adding avoidable complexity?
- Are docs updated where behavior/contracts changed?

## Related Docs

- [`branding.md`](branding.md)
- [`design.md`](design.md)
- [`ingestion.md`](ingestion.md)
- [`query-language.md`](query-language.md)
- [`choices.md`](choices.md)
- [`policies.md`](policies.md)
- [`deployment.md`](deployment.md)

## Keeping This Document Updated

Update when: core product direction changes, testing philosophy shifts, performance posture changes, operational constraints evolve, or new non-negotiable constraints are introduced.
