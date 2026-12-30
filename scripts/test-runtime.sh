#!/usr/bin/env bash
# Runs every Go test of the server inside a container that has ClickHouse and
# MinIO, so nothing else must be running. The integration tests use the
# ClickHouse that WireLog itself starts, with its real settings and users.
# They share its tables, so they run in shards with one ClickHouse each.
#
#   scripts/test-runtime.sh                        everything
#   scripts/test-runtime.sh ./internal/backup ...  go test arguments
#   SHARDS=4                                       optional
#   TEST_SMALL_SERVER=1                            optional, with the settings for 512 MB
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"
image=wlrt-gotest
docker build -q -f scripts/runtime-test/Dockerfile --target gotest -t "$image" . >/dev/null

run=(docker run --rm --name "wlrt-gotest-$$" --init
  -v "$PWD":/src:ro -v wlrt-gomod:/go/pkg/mod -v wlrt-gobuild:/root/.cache/go-build
  -e TEST_CLICKHOUSE_URL=builtin -e SHARDS="${SHARDS:-4}" -e TEST_SMALL_SERVER "$image")
if [[ $# -gt 0 ]]; then
  exec "${run[@]}" go test -count=1 -race -tags runtimetest -timeout 5m "$@"
fi
exec "${run[@]}" bash scripts/runtime-test/all.sh
