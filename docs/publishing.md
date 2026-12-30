# Publishing

How maintainers release the SDKs, the CLI, the docs, the skills, and the examples. [`distribution.md`](distribution.md) explains why they have repositories of their own.

A release pushes to public repositories and registries, which can't be undone: a published version stays published. A maintainer decides on each one. If an agent does the work, it shows the versions and the dry run first, and waits for a yes.

## Tags

| Folder | Tag here | Tag on the copy | Registry |
|---|---|---|---|
| `clients/go` | `client-go/vX.Y.Z` | `vX.Y.Z` | Go module proxy |
| `clients/python` | `client-python/vX.Y.Z` | `vX.Y.Z` | PyPI |
| `clients/typescript` | `client-typescript/vX.Y.Z` | `vX.Y.Z` | npm |
| `tools/cli` | `cli/vX.Y.Z` | `vX.Y.Z` | GitHub releases and Homebrew |
| `docs-site`, `skills`, `examples` | none | none | none |

## The First Publication

The packages now in the registries send to `https://api.wirelog.ai` by default, and the ones here to your own server. So the new ones come out together with this repository, before anyone is told about it:

1. Make the repository public. The Go module's documentation, the READMEs and the security policy link to it.
2. Turn on private vulnerability reporting in its settings, which [`SECURITY.md`](../SECURITY.md) points to.
3. Release the Go, Python and TypeScript clients, then the CLI, at the version numbers in the code. [Coordinated releases](#coordinated-releases) has the order.
4. Copy the docs, skills and examples, and put the docs site online.
5. Install each package from its registry in an empty directory, and send an event to a server of yours.
6. Only then announce it.

## Release tools

Every workflow names its actions by full commit, with the version in a comment, and
its tools by exact version. A tag can be moved to other code; a commit can't. To
update an action, look up the release's commit with
`gh api repos/OWNER/REPO/commits/TAG --jq .sha` and change every workflow that uses it.
Dependabot (`.github/dependabot.yml`) proposes new versions.

After an update of a Go module, ECharts, Tailwind, or the fonts, run
`scripts/notices.py`. It rewrites both `THIRD_PARTY_NOTICES.txt` files, and CI fails
when they are out of date.

## Before a release

1. Work from `main`, clean and up to date with `origin/main`.
2. Confirm the component version in code and the newest registry/tag version.
3. Run the component tests and lint commands below.
4. Commit all coordinated component and documentation changes together.
5. Push `main` before creating release tags.
6. Create and push the tag from the table above.
7. Dry-run the copy from that exact tag and review its path, scan, and diff.
8. Repeat with `--push --approve <printed-sha256>`; then verify the registry.

Run `scripts/mirror-public.sh` without `--push` at any time to check every
copy against the current folders.

## Package versions

| Component | Version locations |
|---|---|
| Go | `clients/go/wirelog.go` `Version` constant |
| Python | `clients/python/pyproject.toml` and `clients/python/src/wirelog/client.py` |
| TypeScript | `clients/typescript/package.json` |
| CLI | None in code; GoReleaser derives it from the public tag |
| Browser | None; deployed with the main application |

When a release changes shared behavior, bump every affected package version in
the same commit. Python's two version declarations must always match.

## Go client

The tag on the copy publishes the Go module.

```bash
# Edit clients/go/wirelog.go and related files.
(cd clients/go && go test -count=1 ./...)

git add clients/go docs
git commit -m "<descriptive message>"
git push origin main

git tag client-go/vX.Y.Z
git push origin client-go/vX.Y.Z
scripts/mirror-public.sh \
  --source client-go/vX.Y.Z --tag vX.Y.Z go
scripts/mirror-public.sh --push --approve <printed-sha256> \
  --source client-go/vX.Y.Z --tag vX.Y.Z go

GOPROXY=https://proxy.golang.org \
  go list -m github.com/wirelogai/wirelog-go@vX.Y.Z
```

## Python client

Building and uploading use only the versions in `requirements-publish.txt`, checked
against their hashes, because they run with the right to publish. The header of that
file says how to update it.

```bash
# Bump both version declarations first.
(
  cd clients/python
  PYTHONPATH=src python3 -m unittest discover -s tests
)

git add clients/python docs
git commit -m "<descriptive message>"
git push origin main

git tag client-python/vX.Y.Z
git push origin client-python/vX.Y.Z
scripts/mirror-public.sh \
  --source client-python/vX.Y.Z --tag vX.Y.Z python
scripts/mirror-public.sh --push --approve <printed-sha256> \
  --source client-python/vX.Y.Z --tag vX.Y.Z python

gh run list --repo wirelogai/wirelog-python --workflow "Publish to PyPI" --limit 3
curl -s https://pypi.org/pypi/wirelog/json | \
  grep -o '"version":"[^"]*"' | head -1
```

The public tag starts the copy's workflow, which PyPI trusts by its repository, so
no token is stored. If the workflow can't be used, `./publish.sh` in a clone of
`wirelog-python`, at the published tag, builds, scans, and uploads the same files.
Start with `./publish.sh --dry-run`. It refuses to run in this repository, in a
checkout with changes, or without `gitleaks`.

## TypeScript client

```bash
# Bump clients/typescript/package.json first.
(cd clients/typescript && pnpm install --frozen-lockfile && pnpm build && pnpm test)

git add clients/typescript docs
git commit -m "<descriptive message>"
git push origin main

git tag client-typescript/vX.Y.Z
git push origin client-typescript/vX.Y.Z
scripts/mirror-public.sh \
  --source client-typescript/vX.Y.Z --tag vX.Y.Z typescript
scripts/mirror-public.sh --push --approve <printed-sha256> \
  --source client-typescript/vX.Y.Z --tag vX.Y.Z typescript

gh run list --repo wirelogai/wirelog-typescript --workflow "Publish to npm" --limit 3
pnpm view wirelog version
```

The public tag starts the copy's npm workflow, which publishes with provenance. npm
trusts it by its repository and the file name `publish.yml` (the package's settings,
under Trusted Publisher, with `npm publish` allowed), so no token is stored. If it
can't be used, `./publish.sh` in a clone of `wirelog-typescript` does the same as the
Python one above.

## CLI

The public `v*` tag starts `tools/cli/.github/workflows/release.yml` after the
copy in `wirelog-cli` is updated. GoReleaser builds Linux, macOS,
and Windows binaries and updates Homebrew.

```bash
(cd tools/cli && go test -count=1 ./... && golangci-lint run ./...)

git add tools/cli docs
git commit -m "<descriptive message>"
git push origin main

git tag cli/vX.Y.Z
git push origin cli/vX.Y.Z
scripts/mirror-public.sh \
  --source cli/vX.Y.Z --tag vX.Y.Z cli
scripts/mirror-public.sh --push --approve <printed-sha256> \
  --source cli/vX.Y.Z --tag vX.Y.Z cli

gh run list --repo wirelogai/wirelog-cli --workflow Release --limit 3
gh release view vX.Y.Z --repo wirelogai/wirelog-cli
```

The public CLI repository must have `HOMEBREW_TAP_TOKEN` with `contents:write`
for both `wirelog-cli` and `homebrew-tap`. Its workflow falls back to the public
repository's `GITHUB_TOKEN`, which can publish the GitHub release but cannot
update the separate tap:

```bash
gh secret set HOMEBREW_TAP_TOKEN --repo wirelogai/wirelog-cli
```

## Docs, skills, and examples

These have no tags. Test the docs site, commit and push `main`, then update the
copies that changed:

```bash
(cd docs-site && pnpm install --frozen-lockfile && pnpm build)

scripts/mirror-public.sh docs
scripts/mirror-public.sh --push --approve <docs-sha256> docs

scripts/mirror-public.sh skills
scripts/mirror-public.sh --push --approve <skills-sha256> skills

scripts/mirror-public.sh examples
scripts/mirror-public.sh --push --approve <examples-sha256> examples
```

Cloudflare Pages builds the `main` branch of `wirelog-docs` and puts it on
docs.wirelog.ai. Its result is a check on the commit. The repository's own workflow
builds the same branch and keeps the result as the artifact `docs-site`.

## Browser SDK and server

`public/wirelog.js` is served by the main application at `/public/wirelog.js`; it does
not have a separate package repository. Run the browser tests and the normal
server checks:

```bash
node --test tests/dashboard_charts.test.mjs tests/wirelog_sdk.test.mjs tests/wirelog_sdk_ratelimit.test.mjs
go test -count=1 ./...
golangci-lint run ./...
```

## Version heuristic

Packages are currently `0.x`. Use a minor bump for user-visible behavior or API
changes and a patch bump for compatible bug fixes. Confirm before any `1.0` or
later major-version bump.

## Coordinated releases

For a cross-client change:

1. Update all implementations, versions, tests, and docs in one
   commit.
2. Push `main`.
3. Create and push all tags.
4. Dry-run, review, then individually approve and copy Go, Python,
   TypeScript, and CLI from their exact tags.
5. Publish registries in that order and verify every version.

Package versions remain independent even though their source history is atomic.

## Tools

`gitleaks` for every copy, `gh` to follow the workflows, `pnpm`, and `uv` for a manual
Python release. A maintainer also needs write access to the copies.

## Failure rules

- **Unknown public tip:** stop. Review and import the public change before
  deliberately changing the recorded baseline; never force-push a copy.
- **Secret, forbidden file, symlink, submodule, or oversized file:** stop and
  remove it from the public component. Never bypass the export guard.
- **Approval mismatch:** rerun the dry run and review the changed export. Never
  reuse or guess a digest.
- **Public tag already exists:** stop. Do not replace or delete it without user
  confirmation.
- **PyPI/npm version already exists:** bump the version; registries are
  immutable.
- **CLI release workflow fails:** inspect it with
  `gh run view <id> --repo wirelogai/wirelog-cli --log-failed`.
- **Homebrew returns 403:** repair `HOMEBREW_TAP_TOKEN`; do not rewrite the CLI
  release tag.

## Cross-doc sync rule

Whenever a step changes, update this document and
[`distribution.md`](distribution.md) in the same commit.
