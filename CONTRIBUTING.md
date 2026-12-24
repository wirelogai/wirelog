# Contributing

Everything lives in this repository: the server, the SDKs, the CLI, the docs site, the skills, and the examples. The other `wirelogai` repositories are copies made for releases, so please open issues and pull requests here.

For anything larger than a fix, open an issue first. [`docs/soul.md`](docs/soul.md) says what WireLog is meant to stay: one container, few settings, and agents first.

## Set Up

You need Go 1.26 or later and Docker.

```bash
cp .env.example .env
docker compose up -d      # a ClickHouse for development
go run ./cmd/wirelog      # http://localhost:3000, with the password in .env
```

## Test

```bash
export TEST_CLICKHOUSE_URL=clickhouse://127.0.0.1:9000/default   # the ClickHouse from above
go test -timeout 30m ./...
golangci-lint run ./...                                          # version 2.16
```

`scripts/check-all.sh` runs everything CI runs, or only the parts you name, such as `scripts/check-all.sh clients`. The SDKs and the docs site need Node 24, pnpm, and Python 3.

A pull request should have:

- a test that fails without the change, against the real databases where they matter
- the documentation that the change affects; [`docs/distribution.md`](docs/distribution.md) lists what changes together
- no new setting or dependency, unless the issue settled on it

[`CLAUDE.md`](CLAUDE.md) has a map of the code, for people as well as agents.

## Security Problems

Report them [privately](SECURITY.md).

## Licence

Your contribution is published under the [MIT licence](LICENSE).
