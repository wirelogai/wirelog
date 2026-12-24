# Repositories and Release Copies

All work happens in this repository, [`wirelogai/wirelog`](https://github.com/wirelogai/wirelog): the server, the SDKs, the CLI, the docs site, the skills, and the examples. One change can therefore update all of them together.

Package registries, `go get`, Homebrew, and agent tools expect small repositories, so some folders are also copied to a repository of their own:

| Folder | Release copy | What it is for |
|---|---|---|
| `clients/go` | `wirelog-go` | `go get github.com/wirelogai/wirelog-go` |
| `clients/python` | `wirelog-python` | `wirelog` on PyPI |
| `clients/typescript` | `wirelog-typescript` | `wirelog` on npm |
| `tools/cli` | `wirelog-cli` | `wl` binaries and Homebrew |
| `docs-site` | `wirelog-docs` | docs.wirelog.ai |
| `skills` | `wirelog-skills` | Agent skills |
| `examples` | `wirelog-examples` | Integration examples |

The browser script, `public/wirelog.js`, is part of the server. `wirelogai/homebrew-tap` is written by the CLI's release workflow.

## Rules for the Copies

- Never commit to a copy. Issues and pull requests belong in this repository.
- `scripts/mirror-public.sh` makes them. Without `--push` it only checks and shows the difference.
- It copies committed files only, one folder at a time, as one new commit on top of the copy's `main`. It never rewrites a copy's history.
- A push needs the checksum that the dry run printed, so exactly what was reviewed is published.
- It refuses symlinks, submodules, credential files, scanner settings, and files over 5 MiB, and scans the rest with `gitleaks` and the rules in `.gitleaks.toml`.
- It stops when a copy's `main` was changed in another way.
- A copied folder must build and pass its tests on its own. The TypeScript client and the docs site therefore have their own lockfiles.

[`publishing.md`](publishing.md) has the steps for a release.

## Changes That Touch Several Places

When the query language changes (syntax, meaning, results, examples), change these in the same commit:

1. `docs/query-language.md`, and `docs/api.md` or `docs/ingestion.md` if they are affected
2. `docs-site`: the query language pages and the guides that use the feature
3. `docs-site/src/llm-instructions.md`, with its copy `public/llms.txt`, which every server offers to agents for its own version
4. `skills/wirelog/SKILL.md`, and the other skills if they are affected

When `choice()`, exposure fields, or choice results change:

- `docs/api.md`, `docs/query-language.md`, `docs/ingestion.md`, `docs/auth.md`, `docs/data-model.md`, `docs/policies.md`, and `docs/client-sdk-contract.md`
- `tools/cli/README.md` and the help of `wl choice`
- `docs-site`: tracking, API, CLI, and agent pages
- all three skills
- `public/wirelog.js`, the SDKs, and the choice fixtures they share

A new SDK starts with [`client-sdk-contract.md`](client-sdk-contract.md). The Go client's `ratelimit.go` is the reference for its limiter.

## Keeping This Document Updated

Update when: a copy is added or removed, the rules for copies change, or a new place must stay in step.
