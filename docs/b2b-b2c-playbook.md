# B2B/B2C Query Playbook

Short starter playbook for analysts and LLM agents.

Important: event names are not hardcoded.
- `signup`, `execution`, `purchase`, etc. are examples only.
- Replace placeholders with event names from your own project.

## 1) How To Use This

1. Discover your event names first.
2. Replace placeholders like `<signup_event>`, `<activation_event>`, `<core_usage_event>`.
3. Use `unique distinct_id` for user-level uniques.
4. Use `user.KEY` fields (for example `user.email_domain`, `user.plan`) for profile segmentation.

## 2) Discover Event Names First

```text
* | last 30d | count by event_type | top 20
* | last 90d | count by event_type | sort event_type asc | limit 10000
```

## 3) Example Queries

### Core (generic)

```text
1. <event_name> | last 7d | count by day
2. <event_name> | where _platform = "web" | last 30d | count
3. user "alice@example.com" | last 90d | list
```

### B2B

```text
4. * | where user.email_domain = "example.com" | last 30d | count by event_type
5. <core_usage_event> | where user.email_domain = "example.com" | last 12w | count by week, user.email
6. * | where user.email_domain = "example.com" | last 12w | unique distinct_id by week
7. * | where user.plan = "enterprise" | last 12w | unique distinct_id by week
8. funnel <signup_event> -> <workspace_created_event> -> <first_value_event> | last 30d
9. * | last 12w | count by user.email_domain | sort count desc | top 20
```

### B2C

```text
10. <signup_event> | last 12w | count by week
11. funnel <signup_event> -> <activation_event> -> <purchase_event> | last 30d
12. retention <signup_event> | last 90d
13. <purchase_event> | last 12w | sum event_properties.amount by week
14. <signup_event> | where user.acquisition_channel = "paid" | last 12w | unique distinct_id by week
15. <churn_event> | last 12w | count by week
```

### Acquisition / UTM Attribution

```text
16. sessions | last 30d | count by session.utm_source
17. sessions | where session.utm_campaign = "<campaign_name>" | last 30d | count by day
18. sessions | last 30d | count by session.referring_domain | top 20
19. <spend_event> | where user_last_session.utm_source = "google" | last 30d | sum event_properties.amount
20. <spend_event> | where user_last_session.language = "de-DE" and user_last_session.timezone = "Europe/Berlin" | last 30d | sum event_properties.amount
21. funnel <signup_event> -> <purchase_event> exclude <support_event> | window 7d
22. lifecycle <core_usage_event> | last 12w | by week
23. stickiness <core_usage_event> | last 30d
```

## Notes

- A funnel counts each user once, at the furthest step they reached (`level`). To get how many reached at least a step, add up its level and all higher ones. See [Reading a funnel](query-language.md#reading-a-funnel).
- `users` source defaults to recently active users (last 30 days by `last_seen`) when no time range is provided.
- `formula` queries are event-level metrics. For stitched user uniques, prefer event queries with `unique distinct_id`.
- Grouped boolean filters are supported with parentheses in `where`.
- If domain or profile filters return empty results, verify those fields are being sent via identify/profile updates.

## 4) Data-Quality Diagnostics

Use these as first-pass confidence checks before making product decisions.

```text
1. sessions | where session.utm_source exists | last 30d | count
2. sessions | last 30d | count
   -- 1 / 2 => % sessions with non-empty utm_source

3. * | where _device_type = "bot" or _browser contains "Headless" or _ua contains "bot" | last 30d | count
4. * | last 30d | count
   -- 3 / 4 => bot/headless share

5. sessions | where session.utm_source not exists | last 30d | count
6. sessions | where session.referring_domain not exists | last 30d | count
7. * | where _path = "" | last 30d | count
   -- quick null/unknown rate checks

8. fields | last 30d
   -- schema drift detector (new/missing keys over time)
```
