# Ingest + Query Principles

This document captures the product-level decisions behind ingestion and query behavior.

## Goals

1. **Permissive ingest:** minimize 4xx responses so teams can ship quickly.
2. **Forgiving queries:** avoid surprising query failures and avoid silently biased metrics.
3. **Stable ergonomics:** preserve familiar `event_properties.KEY` / `user_properties.KEY` query patterns.

## Ingest Behavior

`POST /track` accepts event/user property values as arbitrary JSON values.

- Scalars (`string`, `number`, `bool`, `null`) are accepted.
- Objects/arrays are accepted and stored as JSON strings.
- Only malformed JSON/envelope-level errors should return 400.

Each property map is normalized into:

- Canonical string map (`event_properties`, `user_properties`) for compatibility.
- Numeric map (`*_num`) for numeric query performance.
- Boolean map (`*_bool`) for explicit bool typing.
- Null key list (`*_null`) to preserve explicit null writes.

## Query Behavior

### Numeric aggregations

`sum/avg/min/max/median/p90/p95/p99` use typed numeric maps first, then string fallback with `toFloat64OrNull`.

- Non-numeric values are ignored (treated as NULL), not coerced to zero.
- Aggregate outputs are wrapped with `coalesce(..., 0)` for a predictable API response.
- `latest <field>` projects both the canonical string `last_value` and typed `last_value_num`; numeric aggregations over `last_value` use `last_value_num` and follow the same NULL behavior.

### Numeric comparisons in filters

For `>`, `<`, `>=`, `<=` with numeric literals on property fields:

- Query compiler uses numeric expressions instead of string comparisons.
- If the comparison value is non-numeric, compiler falls back to string semantics.

## Why This Design

This gives a good default developer experience:

- teams can send events without fighting strict typing at ingest,
- analytics math remains trustworthy,
- and existing string-based query patterns continue to work.

## Guardrails for Future Changes

When modifying ingestion or query behavior:

1. Do not increase 400 rates for valid JSON payloads.
2. Do not reintroduce `toFloat64OrZero`-style silent bias for aggregates.
3. Preserve backward compatibility for string-based property queries unless explicitly versioned.
4. Add integration tests for mixed-type properties before changing semantics.
