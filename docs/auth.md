# Authentication & Authorization

One administrator signs in to the web UI with a password. Programs use keys: each project has its own, and one admin key manages projects.

## Keys

| Prefix | Type | Length | Scopes | Use case |
|---|---|---|---|---|
| `pk_` | Public key | 24 chars | `track` | Browser client, client-side tracking |
| `sk_` | Secret key | 32 chars | `track`, `query`, `admin`, `dashboards` | Server-side, full project access |
| `aat_` | Access token | 40 chars | Chosen per token | CLI, agents, automation |
| `ak_` | Instance admin key | 32 chars | Manage every project and policy, start backups | Admin API (`/api/admin/*`) |

Key generation: `internal/service/keys.go`. Uses `crypto/rand` with alphanumeric charset.

`sk_`, `aat_`, and `ak_` keys are stored as SHA-256 hashes and shown once, when they are made. They are random and long enough that a fast hash is safe. `pk_` keys are not secret and stay readable.

### Project Keys

Each project has a default `pk_`/`sk_` pair on the `projects` row and up to 50 additional named keys in `project_api_keys`, for example one per app or environment.

- `kind` is `public` (`pk_`) or `secret` (`sk_`), with the same scopes as the matching default key.
- Revoking an additional key deletes it and takes effect on the next request. The default keys cannot be revoked, only rotated, which does not affect additional keys. The old key stops working at once.
- To rotate without downtime: create an additional key, move integrations to it, then rotate the default key. Between additional keys, watch `last_used_at` on the old one before you revoke it.
- Lookup: `ProjectService.LookupByPublicKey` and `LookupBySecretKey` match the default key or an additional key in one query.

### What a Public Key Can Do

Everyone who opens a page can read its public key, so treat what it sends as claims by strangers. With one, anybody can:

- send any event in the name of any user, up to half of the project's limits. The other half is left for your servers, but other visitors can be refused until the limit starts again;
- link any device to any user, so the device's anonymous events count as theirs;
- set profile properties of any user, except those that were last written with a secret key or a token.

It cannot read anything, or change a protected property. So send what you rely on, such as `email` or `plan`, from your server. Then a visitor cannot change it. A property that only the browser ever set stays open to everybody. Details: [`ingestion.md`](ingestion.md#profiles).

### Access Tokens (`aat_`)

Tokens give a program only the access it needs. Create them in the project's Settings or through `/api/projects/{projectID}/tokens`.

- Scopes are any of `track`, `query`, `admin`, and `dashboards`, and must be named.
- Optional expiry via `expires_in` (Go duration string, e.g. `"720h"`). Without one a token works until it is revoked. The form in Settings suggests 90 days.
- Revoking deletes the token. `last_used_at` is refreshed at most every 10 minutes.
- "Create token and copy instructions" on the Setup page makes one token with `query` and `dashboards` that ends after 90 days, and puts it in the copied agent instructions. The browser does not store it.

Service: `internal/service/tokens.go`.

### Instance Admin Key (`ak_`)

One key for the whole instance manages projects and [policies](policies.md), and starts backups through `/api/admin/*`. None exists until it is created on the instance settings page, which also replaces it and shows when it was made and last used. Service: `internal/service/instance.go`.

### Middleware

`internal/middleware/apikey.go`:

- `APIKeyAuth.Require(scope)` resolves a `pk_`, `sk_`, or `aat_` key to its project and checks the scope. Returns 401 for missing or invalid keys and 403 for insufficient scope.
- `RequireAdminKey` accepts only the `ak_` key.
- Keys come from the `X-API-Key` header. The `key` query parameter works only for `pk_`, because URLs end up in logs.
- Answers to `/query`, `/track`, `/identify`, and `/api/*` carry `Cache-Control: private, no-store`, because a cache in front does not know that `X-API-Key` makes them private.
- For every scope except `track`, a browser's `Origin` must be this server or in the project's `allowed_origins` policy.

A key determines its project. Project IDs in YAML or request bodies are never used, so a key cannot reach another project.

## Administrator Sign-In

`WIRELOG_ADMIN_PASSWORD` (or a file named by `WIRELOG_ADMIN_PASSWORD_FILE`) is required and must have at least 12 characters. There is no default password and no first-run claim page: the server does not start without one.

- `POST /login` compares in constant time (`internal/auth/session.go`).
- Attempts are limited to 10 per minute and 100 per hour for each address, and 100 per minute in total. IPv6 addresses count by /64. An address over its own limit does not use up the total. A browser that has signed in before is counted by itself, and neither by its address nor in the total, so strangers cannot lock the administrator out: signing in also sets a signed `wl_known` cookie for a year. Handler: `internal/handler/login.go`.
- The `wl_session` cookie lasts 14 days. It is `HttpOnly`, `SameSite=Lax`, and `Secure` when the browser used HTTPS: directly, through a trusted proxy, or as the `Origin` it sends with the form says.
- The cookie holds a random ID, its expiry time, and a signature. Signing out stores the ID in `ended_sessions` until then, so a copy of the cookie stops working too. The signing key combines a random key from the `settings` table with the password, so changing the password ends every session. argon2id derives it (64 MB, once at start-up), because a backup holds the random key: whoever reads one and has a cookie would otherwise try passwords quickly.
- A restore replaces the random key, which ends every session. The backup may not know who signed out since.
- Unsafe requests from another site are rejected (`middleware.SameOriginUnsafe`).

`middleware.RequireAdmin` guards the pages and `/api/projects`, `/api/instance`. Pages redirect to `/login`; API calls return JSON `401`.

## Client Address and HTTPS

`X-Forwarded-For` and `X-Forwarded-Proto` are believed only from peers in `WIRELOG_TRUSTED_PROXIES` (loopback by default; `private` adds every direct peer with a private address, but none of the hops before it). `middleware.Clients` walks the forwarded chain from the nearest hop and stops at the first address that is not trusted or cannot be parsed. Rate limits, IP blocking, sign-in throttling, geo headers, and the cookie's `Secure` flag all use the result.

If a proxy is not listed, every visitor appears to come from the proxy's address and shares its limits. When a peer with a private address sends `X-Forwarded-For` without being listed, the server logs one warning and Instance settings shows the same hint. It is only a hint: any caller who reaches the server through such an address can cause it.

Limits count IPv6 callers by their /64 network (`middleware.ClientNetwork`), because one caller usually has a whole one. Events and IP blocking use the full address.

## Query Isolation

Queries run on a separate ClickHouse connection whose user can only read the WireLog database: no writes, and no table functions that reach files or the network. This is a second barrier behind the query compiler, which puts the project filter in every query. `app.New` refuses to start without that connection unless `CLICKHOUSE_URL` is set for development.

## Gotchas

- `pk_` keys are safe in client-side code: they can send events, including choice exposures, but never read. See [what they can do](#what-a-public-key-can-do).
- `sk_` and `ak_` keys must never reach a browser or a public repository. Prefer an `aat_` token with only the scopes a program needs.
- Signing out ends one session. To end every session, change the password. That replaces no keys: see [If Someone Else Had Access](deployment.md#if-someone-else-had-access).
- After the password changes, no browser counts as having signed in before. Until the administrator signs in again, many strangers together can hold up the sign-in.
- Sessions depend on the password itself: changing it and then changing it back makes unexpired cookies from before valid again.
- Rate-limit counters are in memory, so a restart clears them.

## Keeping This Document Updated

This document should evolve with the codebase. When making significant changes, consider whether this doc needs updates.

The code is ground truth. If you find any inconsistencies, update this document.

Update when: key types or scopes change, sign-in or session handling changes, forwarding rules change.
