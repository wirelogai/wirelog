#!/usr/bin/env bash
# Tests and lints every component. CI runs the same parts side by side.
#
#   scripts/check-all.sh [part...]    default: all of them
#
# Parts: guards server lint clients cli docs vulnerabilities container
# The server and container parts need Docker, and nothing else running.
set -euo pipefail

repo_root="$(git rev-parse --show-toplevel)"
readonly repo_root

run_in() {
  local directory="$1"
  shift

  echo "==> ${directory}: $*"
  (
    cd "${repo_root}/${directory}"
    "$@"
  )
}

part_guards() {
  run_in . shellcheck scripts/*.sh scripts/runtime-test/*.sh
  run_in . scripts/test-publish-guards.sh
  run_in . scripts/notices.py --check
  run_in . cmp docs-site/src/llm-instructions.md public/llms.txt
}

part_server() { run_in . scripts/test-runtime.sh; }

part_lint() {
  run_in . golangci-lint run ./...
  # The second run sees the files that only test images contain.
  GOOS=linux run_in . golangci-lint run --build-tags runtimetest ./...
  run_in tools/cli golangci-lint run ./...
}

part_clients() {
  run_in . node --test tests/dashboard_charts.test.mjs tests/wirelog_sdk.test.mjs tests/wirelog_sdk_ratelimit.test.mjs
  run_in clients/go go test -count=1 ./...
  run_in clients/python env PYTHONPATH=src python3 -m unittest discover -s tests
  run_in clients/typescript pnpm install --frozen-lockfile
  run_in clients/typescript pnpm run build
  run_in clients/typescript pnpm test
}

part_cli() { run_in tools/cli go test -count=1 ./...; }

part_docs() {
  run_in docs-site pnpm install --frozen-lockfile
  run_in docs-site pnpm run build
}

# Known vulnerabilities that our Go code reaches, in modules and in the Go
# release itself. A finding in the standard library means: update Go.
part_vulnerabilities() {
  local module
  for module in . tools/cli clients/go; do
    run_in "$module" go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...
  done
}

part_container() { run_in . scripts/e2e-container.sh; }

if [[ $# -eq 0 ]]; then
  set -- guards server lint clients cli docs vulnerabilities container
fi
for part in "$@"; do
  if ! declare -F "part_${part}" >/dev/null; then
    echo "unknown part: ${part}" >&2
    exit 2
  fi
  "part_${part}"
done
echo "All passed: $*"
