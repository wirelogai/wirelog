#!/usr/bin/env bash
# Runs inside the test container; see scripts/test-runtime.sh.
set -uo pipefail

out="$(mktemp -d)"
flags=(-race -tags runtimetest)
# shellcheck disable=SC2046 # package names have no spaces
go test -count=1 "${flags[@]}" -timeout 10m $(go list "${flags[@]:1}" ./... | grep -v '^wirelog/tests$') >"$out/packages" 2>&1 &
packages=$!

failed=0
if go test -c "${flags[@]}" -o "$out/tests.bin" ./tests; then
  cd tests || exit 1
  "$out/tests.bin" -test.list . 2>/dev/null | grep '^Test' >"$out/list"
  pids=()
  for ((shard = 0; shard < SHARDS; shard++)); do
    names="$(awk -v s="$shard" -v n="$SHARDS" 'NR % n == s' "$out/list" | paste -sd'|' -)"
    "$out/tests.bin" -test.count=1 -test.v -test.timeout 10m -test.run "^($names)\$" >"$out/shard$shard" 2>&1 &
    pids+=($!)
  done
  for pid in "${pids[@]}"; do wait "$pid" || failed=1; done
  want="$(wc -l <"$out/list")"
  got="$(cat "$out"/shard* | grep -c '^--- PASS')"
  echo "wirelog/tests: $got of $want passed"
  [[ "$got" -eq "$want" ]] || failed=1
else
  failed=1
fi
wait "$packages" || failed=1
grep -v 'no test files' "$out/packages"
if [[ $failed -ne 0 ]]; then
  for log in "$out"/shard*; do
    # Only what surrounds a failure: a passing test's log says nothing.
    awk '/^=== RUN +[^\/]*$/ {buf = ""} {buf = buf $0 "\n"} /^(--- (FAIL|SKIP)|panic:|FAIL)/ {printf "%s", buf; buf = ""}' "$log"
  done
  echo "FAILED"
fi
exit "$failed"
