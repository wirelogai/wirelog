#!/usr/bin/env bash
# What only whole containers can prove: the image that people run, kills at the
# worst moments, two containers on one bucket, a full disk, and where secrets go.
# The Go tests cover everything else against the same ClickHouse and object store.
# Scenarios run side by side, each with its own containers, volumes and bucket.
# Everything it creates carries its own label and is removed at the end.
#
# Most scenarios use a test build, which has short intervals, points to crash at
# and two routes under /test/. Those named api_ use the image that people run,
# and only its public API.
#
#   scripts/e2e-container.sh [scenario...]     default: all
#   JOBS=6 KEEP=1 SKIP_BUILD=1                 optional
#   IMAGE_NAME=wlrt-mine                       optional, for two checkouts at once
set -uo pipefail

cd "$(git rev-parse --show-toplevel)" || exit 1
JOBS="${JOBS:-6}"
RUN="wle2e-$$"
OUT="$(mktemp -d -t wle2e.XXXXXX)"
IMAGE="${IMAGE_NAME:-wlrt-one}:test"
REAL_IMAGE="${IMAGE_NAME:-wlrt-one}:prod"
STORE_IMAGE=wlrt-store
BUSYBOX=busybox:1.37.0@sha256:5b0da975d434fb4475a57a353c505122dffbe8b066b7414a3a4391e20bc41028
NGINX=nginx:1.29-alpine@sha256:5616878291a2eed594aee8db4dade5878cf7edcb475e59193904b198d9b830de
CADDY=caddy:2-alpine@sha256:003a97808e781aa9f7e75cc2f43d34d461099031faf5e20faefb9f61126836f0
KEY=KEYIDSENTINEL
SECRET=SECRETSENTINEL
PASSWORD=ADMINSENTINEL1

SCENARIOS="api_round_trip api_erased_after_backup kill_upload kill_backup kill_restore two_together
  old_returns clickhouse_killed secrets first_start_killed low_disk ingest_during_backup
  behind_proxy"

cleanup() {
  [[ "${KEEP:-0}" == 1 ]] && { echo "kept: containers with label run=$RUN, logs in $OUT"; return; }
  local ids
  ids="$(docker ps -aq --filter "label=run=$RUN")"
  # shellcheck disable=SC2086 # a list of IDs
  [[ -n "$ids" ]] && docker rm -f -v $ids >/dev/null
  ids="$(docker volume ls -q --filter "label=run=$RUN")"
  # shellcheck disable=SC2086
  [[ -n "$ids" ]] && docker volume rm $ids >/dev/null
  docker network rm "$RUN" >/dev/null 2>&1
  rm -rf "$OUT"
}

# --- helpers, used inside a scenario, where $S is its name ---

fail() { echo "FAILED: $*"; exit 1; }

# has reads all of its input. grep -q stops early, and under pipefail the
# writer's broken pipe would then turn a match into a miss.
has() { grep -c -- "$1" >/dev/null; }

store() { # NAME: starts a store with one bucket per scenario
  local buckets
  # shellcheck disable=SC2086
  buckets="$(printf '/d/%s ' ${SCENARIOS//_/-})"
  docker run -d --name "$RUN-$1" --label "run=$RUN" --network "$RUN" -e MINIO_REGION=eu-test-1 \
    -e MINIO_ROOT_USER=$KEY -e MINIO_ROOT_PASSWORD=$SECRET "$STORE_IMAGE" \
    sh -c "mkdir -p $buckets && exec minio server /d" >/dev/null
  local _
  for _ in $(seq 100); do
    docker exec "$RUN-$1" wget -q -O /dev/null http://127.0.0.1:9000/minio/health/ready 2>/dev/null && return
    sleep 0.1
  done
  fail "store did not start"
}

s3() { # ls|get|put|rm|size KEY
  docker exec -i -e S3_URL="http://127.0.0.1:9000/${S//_/-}" -e S3_KEY_ID=$KEY -e S3_SECRET=$SECRET \
    -e S3_REGION=eu-test-1 "$RUN-${STORE:-store}" s3ctl "$@"
}

volume() { docker volume create --label "run=$RUN" "$RUN-$S-$1" >/dev/null; }

start() { # CONTAINER VOLUME [docker arguments]: WireLog with the scenario's bucket
  local name="$1" vol="$2"
  shift 2
  bare "$name" "$vol" -e WIRELOG_BUCKET_URL="http://$RUN-${STORE:-store}:9000/${S//_/-}/pre/fix" \
    -e WIRELOG_BUCKET_KEY_ID=$KEY -e WIRELOG_BUCKET_SECRET=$SECRET -e WIRELOG_BUCKET_REGION=eu-test-1 \
    -e WIRELOG_TEST_LEASE_TTL=6s -e WIRELOG_TEST_LEASE_RENEW=1s -e WIRELOG_TEST_RECONNECT=1s "$@"
}

bare() { # CONTAINER VOLUME [docker arguments]: WireLog without a bucket
  local name="$1" vol="$2"
  shift 2
  docker run -d --name "$RUN-$S-$name" --label "run=$RUN" --label wirelog=1 --network "$RUN" \
    -v "$RUN-$S-$vol:/data" -p 127.0.0.1::3000 -e WIRELOG_ADMIN_PASSWORD=$PASSWORD \
    -e WIRELOG_CLICKHOUSE_MEMORY_MB=1024 "$@" "${USE_IMAGE:-$IMAGE}" >/dev/null || fail "docker run $name"
}

url() { # CONTAINER
  local port
  port="$(docker port "$RUN-$S-$1" 3000/tcp | head -1)"
  echo "http://127.0.0.1:${port##*:}"
}

api() { # COMMAND CONTAINER [arguments]: the public API, with the scenario's keys
  local command="$1" name="$2"
  shift 2
  PASSWORD="$PASSWORD" python3 scripts/runtime-test/api.py "$command" "$(url "$name")" "$OUT/$S.${STATE:-keys}" "$@" ||
    fail "api $command on $name"
}

call() { # CONTAINER METHOD PATH [curl arguments]
  local port name="$1" method="$2" path="$3"
  shift 3
  port="$(docker port "$RUN-$S-$name" 3000/tcp | head -1)"
  curl -sS -m 60 -X "$method" -H "Authorization: Bearer $PASSWORD" -H "Accept: application/json" "http://127.0.0.1:${port##*:}$path" "$@"
}

generate() { # CONTAINER PARAMETERS: adds synthetic events
  local answer
  answer="$(call "$1" POST "/test/generate?$2")"
  [[ "$answer" == '{}' ]] || fail "generate $2 answered: $answer"
}

sql() { # CONTAINER QUERY: the only column, as a JSON list of strings
  call "$1" GET /test/query --get --data-urlencode "sql=$2"
}

running() { [[ "$(docker inspect -f '{{.State.Running}}' "$RUN-$S-$1")" == true ]]; }
logs() { docker logs "$RUN-$S-$1" 2>&1; }

ready() { # CONTAINER
  local _
  for _ in $(seq 300); do
    call "$1" GET /readyz 2>/dev/null | has '"status":"ready"' && return
    running "$1" || { logs "$1" | tail -5; fail "$1 exited instead of getting ready"; }
    sleep 0.1
  done
  fail "$1 did not get ready"
}

exits() { # CONTAINER TEXT: ends by itself with a failure and says TEXT
  local _
  for _ in $(seq 300); do
    running "$1" || break
    sleep 0.1
  done
  running "$1" && fail "$1 is still running"
  [[ "$(docker inspect -f '{{.State.ExitCode}}' "$RUN-$S-$1")" == 0 ]] && fail "$1 exited with 0"
  logs "$1" | has "$2" || { logs "$1" | tail -5; fail "$1 did not say: $2"; }
}

said() { # CONTAINER TEXT: waits for a log line
  local _
  for _ in $(seq 300); do
    logs "$1" | has "$2" && return
    sleep 0.1
  done
  logs "$1" | tail -5
  fail "$1 did not say: $2"
}

backup_state() { # CONTAINER STATE
  local _
  for _ in $(seq 200); do
    call "$1" GET /readyz | has "\"state\":\"$2\"" && return
    sleep 0.1
  done
  fail "$1 backups are not $2: $(call "$1" GET /readyz)"
}

stop() { # CONTAINER: a clean stop, exit code 0
  docker stop -t 60 "$RUN-$S-$1" >/dev/null
  local code
  code="$(docker inspect -f '{{.State.ExitCode}}' "$RUN-$S-$1")"
  [[ "$code" == 0 ]] || { logs "$1" | tail -5; fail "$1 stopped with $code"; }
}

crash() { docker kill -s KILL "$RUN-$S-$1" >/dev/null || fail "kill $1"; }
destroy() { # VOLUME CONTAINER...: removes a disk and every container that used it
  local vol="$1" name
  shift
  for name in "$@"; do docker rm -f "$RUN-$S-$name" >/dev/null || fail "remove $name"; done
  docker volume rm "$RUN-$S-$vol" >/dev/null || fail "destroy $vol"
}

digest() { # CONTAINER: describes every event and session, to compare two servers
  # One table at a time on two threads: reading every column of all three at once
  # can need more than the memory limit.
  local table
  {
    for table in events events_by_user; do
      sql "$1" "SELECT '$table ' || toString(count()) || ' ' || toString(groupBitXor(cityHash64(* EXCEPT (_date)))) FROM $table FINAL SETTINGS max_threads = 2"
    done
    sql "$1" "SELECT 'sessions ' || toString(sum(n)) || ' ' || toString(groupBitXor(cityHash64(session_id, n, a, b, url, page, last))) FROM (
      SELECT session_id, sum(event_count) n, min(min_time) a, max(max_time) b, argMinMerge(landing_url) url,
        argMaxMerge(exit_path) page, argMaxMerge(last_event) last FROM sessions_agg GROUP BY project_id, session_id) SETTINGS max_threads = 2"
  } | tr ',' '\n' | tr -d '[]' | sort
}

same() { # EXPECTED CONTAINER
  local got
  got="$(digest "$2")"
  [[ "$got" == *'"events '*'"events_by_user '*'"sessions '* && "$got" == "$1" ]] || fail "content differs
  expected $1
  got      $got"
}

# seed starts "a", fills it and makes one good backup of everything.
seed() {
  volume v
  start a v "$@"
  ready a
  backup_state a ok
  generate a "rows=30000&days=60"
  api backup a
}

# --- scenarios ---

kill_backup() { # at each step between its parts
  local want point name=a
  seed
  for point in backup-after-events backup-before-manifest backup-after-manifest; do
    stop "$name"
    name="$point"
    start "$name" v -e WIRELOG_TEST_FAILPOINT="$point"
    ready "$name"
    generate "$name" "rows=2000&days=2&offset=90000"
    want="$(digest "$name")"
    (api backup "$name" >/dev/null 2>&1) &
    said "$name" "FAILPOINT $point"
    crash "$name"
    # The same disk starts at once, whatever state the backup was in.
    name="after-$point"
    start "$name" v
    ready "$name"
    same "$want" "$name"
    api backup "$name"
  done
  stop "$name"
  volume w
  start b w
  ready b
  same "$want" b
}

kill_upload() { # while ClickHouse itself is uploading, then while it is downloading
  local want before now _
  seed -e WIRELOG_CLICKHOUSE_MEMORY_MB=2048
  for _ in 1 2 3 4; do generate a "rows=250000&days=60&offset=100000"; done
  api backup a
  want="$(digest a)"
  before="$(s3 ls pre/fix/backups/ | cut -d/ -f4 | sort -u | tail -1)"
  for _ in 1 2 3; do generate a "rows=250000&days=60&offset=2000000"; done
  (api backup a >/dev/null 2>&1) &
  for _ in $(seq 200); do
    now="$(s3 ls pre/fix/backups/ | cut -d/ -f4 | sort -u | tail -1)"
    [[ "$now" != "$before" ]] && break
  done
  crash a
  [[ "$now" != "$before" ]] || fail "the upload never began"
  s3 ls "pre/fix/backups/$now/manifest.json" | has . && fail "too late: the backup had finished"
  # The unfinished one does not exist: an empty disk gets the one before it.
  volume w
  sleep 7
  # Killed again, now while ClickHouse is downloading the events. The watcher
  # starts first, because the download takes about a second.
  docker run -d --name "$RUN-$S-watch" --label "run=$RUN" -v "$RUN-$S-w:/d" "$BUSYBOX" sh -c \
    'until [ "$(du -sm /d/clickhouse/store 2>/dev/null | cut -f1)" -ge 5 ] 2>/dev/null; do sleep 0.01; done' >/dev/null
  start b w -e WIRELOG_CLICKHOUSE_MEMORY_MB=2048
  timeout 30 docker wait "$RUN-$S-watch" >/dev/null || fail "the download never began"
  crash b
  logs b | has "restoring backup $before" || fail "restored the wrong backup"
  logs b | has "Restore: finished" && fail "too late: the restore had finished"
  start c w -e WIRELOG_CLICKHOUSE_MEMORY_MB=2048
  ready c
  said c "a restore did not finish"
  same "$want" c
}

kill_restore() { # at each step, one restore after the other on the same disk
  local want point
  seed
  want="$(digest a)"
  stop a
  volume w
  for point in restore-after-sqlite restore-after-events restore-before-claim restore-before-finish; do
    start "$point" w -e WIRELOG_TEST_FAILPOINT="$point"
    said "$point" "FAILPOINT $point"
    call "$point" GET /readyz | has 'not ready: restoring' || fail "should report restoring"
    [[ "$(call "$point" POST /track -o /dev/null -w '%{http_code}')" == 503 ]] || fail "served during a restore"
    crash "$point"
  done
  start b w
  ready b
  said b "a restore did not finish"
  same "$want" b
}

two_together() {
  local name up=0
  volume v
  volume w
  start a v &
  start b w &
  wait
  for name in a b; do
    local _
    for _ in $(seq 200); do
      running $name || break
      call $name GET /readyz 2>/dev/null | has '"status":"ready"' && { up=$((up + 1)); break; }
      sleep 0.1
    done
  done
  [[ $up == 1 ]] || fail "$up containers are serving, expected 1"
  if running a; then exits b "another WireLog container is using this bucket"; else exits a "another WireLog container is using this bucket"; fi
}

old_returns() {
  local want
  seed
  want="$(digest a)"
  docker pause "$RUN-$S-a" >/dev/null
  sleep 7
  volume w
  start b w
  ready b
  same "$want" b
  docker unpause "$RUN-$S-a" >/dev/null
  exits a "another WireLog container took over this bucket"
  start c v
  exits c "\(is stale\|another WireLog container is using\)"
  running b || fail "the new container was disturbed"
  api backup b
  stop b
  start d v
  exits d "this disk is stale"
}


clickhouse_killed() {
  local want
  seed
  want="$(digest a)"
  docker run --rm --pid "container:$RUN-$S-a" --user 0 "$BUSYBOX" pkill -9 -f 'clickhouse server' || fail "no ClickHouse process"
  exits a "ClickHouse exited unexpectedly"
  start b v
  ready b
  same "$want" b
}

first_start_killed() { # at any moment of a first start, the next one must work
  local delay
  for delay in 0.3 0.6 0.9 1.2 1.5 1.8; do
    volume "v$delay"
    local bucket="WIRELOG_BUCKET_URL=http://$RUN-store:9000/${S//_/-}/$delay"
    start "a$delay" "v$delay" -e "$bucket"
    sleep "$delay"
    crash "a$delay"
    start "b$delay" "v$delay" -e "$bucket"
    ready "b$delay"
    generate "b$delay" "rows=100"
    docker rm -f "$RUN-$S-a$delay" "$RUN-$S-b$delay" >/dev/null
  done
}

behind_proxy() { # with the very lines that docs/deployment.md gives
  local proxy path key="X-API-Key: pk_00000000-0000-0000-0000-000000000001"
  recipe() { # LANGUAGE: that block of the guide, for a WireLog on this network
    awk -v want="\`\`\`$1" '$0 == "```" { on = 0 } on { print } $0 == want { on = !done; done = 1 }' docs/deployment.md |
      sed "s/127\.0\.0\.1:3001/$RUN-$S-a:3001/"
  }
  { echo 'events {} http { server { listen 80;'; recipe nginx; echo 'location / { return 404; } } }'; } >"$OUT/nginx.conf"
  { echo ':80 {'; recipe caddyfile; echo 'respond 404'; echo '}'; } >"$OUT/Caddyfile"
  has :3001/ <"$OUT/nginx.conf" || fail "the guide has no lines for nginx"
  has :3001 <"$OUT/Caddyfile" || fail "the guide has no lines for Caddy"
  for path in README.md docs/deployment.md; do # what the recipes need, in each command that starts WireLog
    [[ "$(grep -c '^docker run -d --name wirelog' "$path")" == "$(grep -c -- '-p 127.0.0.1:3001:3001' "$path")" ]] || fail "$path starts WireLog without port 3001"
  done
  volume v
  bare a v -e WIRELOG_TRUSTED_PROXIES=private
  ready a
  docker create --name "$RUN-$S-nginx" --label "run=$RUN" --network "$RUN" -p 127.0.0.1::80 "$NGINX" >/dev/null || fail nginx
  docker cp -q "$OUT/nginx.conf" "$RUN-$S-nginx:/etc/nginx/nginx.conf"
  docker create --name "$RUN-$S-caddy" --label "run=$RUN" --network "$RUN" -p 127.0.0.1::80 "$CADDY" >/dev/null || fail caddy
  docker cp -q "$OUT/Caddyfile" "$RUN-$S-caddy:/etc/caddy/Caddyfile"
  for proxy in nginx caddy; do
    docker start "$RUN-$S-$proxy" >/dev/null
    local port site _
    port="$(docker port "$RUN-$S-$proxy" 80/tcp | head -1)"
    site="http://127.0.0.1:${port##*:}/wl"
    for _ in $(seq 100); do [[ "$(curl -sS -m 5 "$site/healthz" 2>/dev/null)" == ok ]] && break; sleep 0.1; done
    [[ "$(curl -sS -m 5 "$site/healthz")" == ok ]] || { docker logs "$RUN-$S-$proxy" 2>&1 | tail -5; fail "$proxy does not reach WireLog"; }
    curl -sS "$site/wirelog.js" | has sendBeacon || fail "$proxy: no script"
    for path in login dashboard settings readyz query api/projects test/query public/dashboard.js; do
      [[ "$(curl -sS -o /dev/null -w '%{http_code}' "$site/$path")" == 404 ]] || fail "$proxy shows /$path"
    done
    [[ "$(curl -sS "$site/track" -H "$key" -H 'X-Forwarded-For: 6.6.6.6' -H 'CF-IPCity: Forged' \
      -d "{\"event_type\":\"$proxy\",\"origin\":\"client\"}")" == '{"accepted":1}' ]] || fail "$proxy: event refused"
  done
  sleep 2
  # The address is the one that connected to the proxy: not the proxy's, and not what the visitor claims.
  local gateway
  gateway="$(docker network inspect -f '{{(index .IPAM.Config 0).Gateway}}' "$RUN")"
  [[ "$(sql a "SELECT concat(event_type, ' ', _ip, ' ', _geo_city) FROM events WHERE event_type IN ('nginx', 'caddy') ORDER BY event_type")" == \
    "[\"caddy $gateway \",\"nginx $gateway \"]" ]] || fail "stored: $(sql a "SELECT concat(event_type, ' ', _ip, ' ', _geo_city) FROM events ORDER BY event_type"), not $gateway"
}

low_disk() {
  docker volume create --label "run=$RUN" --opt type=tmpfs --opt device=tmpfs --opt o=size=700m,uid=65532,gid=65532,mode=700 \
    "$RUN-$S-v" >/dev/null
  bare a v
  ready a
  local key="X-API-Key: pk_00000000-0000-0000-0000-000000000001" code
  track() { call a POST "/$1" -H "$key" -d '{"event_type":"x","user_id":"u"}' -o /dev/null -w '%{http_code}'; }
  [[ "$(track track)$(track identify)" == 200200 ]] || fail "events should be welcome"
  docker run --rm -v "$RUN-$S-v:/d" "$BUSYBOX" sh -c 'dd if=/dev/zero of=/d/tmp/fill bs=1M count=$(($(df -m /d | awk "END {print \$4}") - 40)) 2>/dev/null'
  said a "Refusing events: the disk is nearly full" &
  for _ in $(seq 80); do code="$(track track)"; [[ "$code" == 503 ]] && break; sleep 0.1; done
  wait
  [[ "$code$(track identify)" == 503503 ]] || fail "events should be refused, got $code"
  digest a | has '"events ' || fail "reading should still work"
  call a GET /readyz | has '"status":"ready".*"warning":"disk"' || fail "a full disk is a warning: $(call a GET /readyz)"
  docker run --rm -v "$RUN-$S-v:/d" "$BUSYBOX" rm /d/tmp/fill
  for _ in $(seq 80); do code="$(track track)"; [[ "$code" == 200 ]] && break; sleep 0.1; done
  [[ "$code" == 200 ]] || fail "events should be welcome again"
}

ingest_during_backup() { # nothing lost, nothing doubled, and tables that agree
  local sent stored doubled total
  volume v
  start a v -e WIRELOG_CLICKHOUSE_MEMORY_MB=2048
  ready a
  backup_state a ok
  for _ in 1 2 3; do generate a "rows=100000&days=60"; done
  api load a 0 0 # only makes the projects
  local seconds="${LOAD_SECONDS:-15}" # slow machines need longer for the same number of backups
  api load a 1000 "$seconds" >"$OUT/$S.sent" &
  total=$((300000 + 1000 * seconds))
  local sender=$! backups=0 until=$((SECONDS + seconds - 4))
  while [[ $SECONDS -lt $until ]]; do # the last one ends before the events do
    api backup a
    backups=$((backups + 1))
  done
  kill -0 "$sender" 2>/dev/null || fail "the last backup ended after the events did"
  wait "$sender" || fail "$(cat "$OUT/$S.sent")"
  cat "$OUT/$S.sent"
  logs a | grep 'writes waited' | sed -E 's/.*waited //' | sort | uniq -c
  [[ $backups -ge 3 ]] || fail "only $backups backups ran"
  # A second insert of the same events would be invisible in events, but it
  # would count twice in the sessions.
  local agree="SELECT concat(toString((SELECT count() FROM events FINAL)), ' ', toString((SELECT count() FROM events_by_user FINAL)), ' ', toString((SELECT sum(event_count) FROM sessions_agg)))"
  stored="$(sql a "$agree")"
  [[ "$stored" == "[\"$total $total $total\"]" ]] || fail "stored: $stored"
  # The last backup was cut while events arrived. Its tables must agree too.
  stop a
  volume w
  start b w
  ready b
  stored="$(sql b "$agree")"
  read -r sent doubled _ <<<"$(tr -d '[]"' <<<"$stored")"
  [[ "$stored" == "[\"$sent $sent $sent\"]" && "$sent" -gt 300000 && "$sent" -lt "$total" ]] || fail "restored: $stored $doubled"
  echo "$backups backups, the last one with $sent of $total events"
}

api_round_trip() { # one of everything, a lost machine, and all of it back
  USE_IMAGE="$REAL_IMAGE"
  # As docs/deployment.md and compose.example.yml run it.
  local locked=(--read-only --tmpfs /tmp --cap-drop ALL --security-opt no-new-privileges)
  volume v
  start a v "${locked[@]}"
  ready a
  backup_state a ok
  api setup a
  api erase a user-3
  api answers a >"$OUT/$S.want"
  has user-3 <"$OUT/$S.want" && fail "the erased user still answers"
  api backup a
  stop a
  destroy v a
  volume v
  start b v "${locked[@]}"
  ready b
  api answers b >"$OUT/$S.got"
  diff "$OUT/$S.want" "$OUT/$S.got" || fail "the answers changed"
  api check b
  logs b | has "Restore: finished" || fail "nothing was restored"
}

api_erased_after_backup() { # the disk is lost before any backup knows of the erasure
  USE_IMAGE="$REAL_IMAGE"
  volume v
  start a v
  ready a
  backup_state a ok
  api setup a
  api erase a user-5 # ClickHouse numbers restored rows after the deletions before
  api backup a
  api erase a user-3
  api answers a >"$OUT/$S.want"
  stop a
  destroy v a
  volume v
  start b v
  ready b
  api answers b >"$OUT/$S.got"
  diff "$OUT/$S.want" "$OUT/$S.got" || fail "the erased user came back"
  has user-4 <"$OUT/$S.got" || fail "the other users are gone"
  api erase b user-4
  api answers b >"$OUT/$S.got"
  has user-4 <"$OUT/$S.got" && fail "a deletion after the restore did nothing"
  return 0
}


configs() { docker cp "$RUN-$S-a:/tmp" - | tar -t | grep -c 'wirelog-clickhouse-[^/]*/$'; }

secrets() {
  local files
  volume v
  files="$OUT/$S.d"
  mkdir -p "$files"
  # Secrets from files this time, as with Docker secrets.
  docker create --name "$RUN-$S-a" --label "run=$RUN" --label wirelog=1 --network "$RUN" -v "$RUN-$S-v:/data" \
    -p 127.0.0.1::3000 -e WIRELOG_ADMIN_PASSWORD_FILE=/etc/pw -e WIRELOG_BUCKET_URL="http://$RUN-store:9000/$S/x" \
    -e WIRELOG_BUCKET_KEY_ID_FILE=/etc/id -e WIRELOG_BUCKET_SECRET_FILE=/etc/secret -e WIRELOG_BUCKET_REGION=eu-test-1 "$IMAGE" >/dev/null
  echo "$PASSWORD" >"$files/pw"; echo "$KEY" >"$files/id"; echo "$SECRET" >"$files/secret"
  chmod 644 "$files"/*
  for f in pw id secret; do docker cp -q "$files/$f" "$RUN-$S-a:/etc/$f"; done
  docker start "$RUN-$S-a" >/dev/null
  ready a
  generate a "rows=1000"
  api backup a
  # Provoke errors that could quote a credential.
  sql a "BACKUP DATABASE wirelog TO S3(wirelog_bucket, 'x/../../..')" >"$files/error"
  sql a "SYSTEM FLUSH LOGS" >/dev/null
  grep -q SENTINEL "$files/error" && fail "in an error message"
  [[ "$(sql a "SELECT toString(countIf(position(concat(query, exception), concat('SENTI', 'NEL')) > 0)) || ' ' || toString(countIf(query LIKE 'BACKUP%') > 0) FROM system.query_log")" == '["0 1"]' ]] ||
    fail "in system.query_log, or the log holds no backup"
  docker top "$RUN-$S-a" | has clickhouse || fail "docker top shows no ClickHouse"
  docker top "$RUN-$S-a" | has SENTINEL && fail "in the process list"
  docker run --rm --pid "container:$RUN-$S-a" --user 0 --cap-add SYS_PTRACE "$BUSYBOX" sh -c \
    'printf "SENTI%s" NEL >/tmp/p; cat /proc/[0-9]*/cmdline /proc/[0-9]*/environ 2>/dev/null | grep -cf /tmp/p >/dev/null' && fail "in a process environment"
  # Nor may another process of the same user, as ClickHouse is, read ours.
  docker run --rm --pid "container:$RUN-$S-a" --user 65532 "$BUSYBOX" cat /proc/1/environ >/dev/null 2>&1 && fail "PID 1 is open to its own user"
  [[ "$(docker run --rm --pid "container:$RUN-$S-a" --user 65532 "$BUSYBOX" sh -c \
    'for p in /proc/[0-9]*; do grep -q -e wirelog -e clickhouse "$p/cmdline" && grep "Max core" "$p/limits"; done' | grep -c ' 0  *0 ')" == 2 ]] || fail "core dumps are on"
  # The config with the bucket's secret must not pile up behind kills.
  [[ "$(configs)" == 1 ]] || fail "$(configs) configs"
  crash a
  docker start "$RUN-$S-a" >/dev/null
  ready a
  [[ "$(configs)" == 1 ]] || fail "$(configs) configs after a kill"
  stop a
  [[ "$(configs)" == 0 ]] || fail "$(configs) configs after a stop"
  docker run --rm -v "$RUN-$S-v:/d" "$BUSYBOX" grep -rlq SENTINEL /d && fail "on the volume"
  return 0
}

# --- main ---

if [[ $# -gt 0 ]]; then SELECTED="$*"; else SELECTED="$SCENARIOS"; fi
if [[ "${SKIP_BUILD:-0}" != 1 ]]; then
  docker build -q --build-arg GOTAGS=runtimetest -t "$IMAGE" . >"$OUT/build1" 2>&1 &
  docker build -q -t "$REAL_IMAGE" . >"$OUT/build3" 2>&1 &
  docker build -q -f scripts/runtime-test/Dockerfile --target store -t "$STORE_IMAGE" . >"$OUT/build2" 2>&1 &
  wait
  docker image inspect "$IMAGE" "$REAL_IMAGE" "$STORE_IMAGE" >/dev/null 2>&1 || { cat "$OUT"/build?; exit 1; }
fi
trap cleanup EXIT
docker network create "$RUN" >/dev/null
(store store) || exit 1

began=$SECONDS
for S in $SELECTED; do
  while [[ "$(jobs -rp | wc -l)" -ge "$JOBS" ]]; do sleep 0.1; done
  (
    t=$SECONDS
    if ("$S") >"$OUT/$S.log" 2>&1; then
      echo "ok      $S ($((SECONDS - t))s)"
      [[ "$S" == ingest_during_backup ]] && sed 's/^/        /' "$OUT/$S.log"
    else
      echo "FAILED  $S ($((SECONDS - t))s)"
      sed 's/^/        /' "$OUT/$S.log" | tail -15
      touch "$OUT/failed"
    fi
  ) &
done
wait

# No container, in any scenario, may have logged a secret.
for id in $(docker ps -aq --filter "label=run=$RUN" --filter label=wirelog=1); do
  if docker logs "$id" 2>&1 | has SENTINEL; then
    echo "FAILED  a secret is in the log of $(docker inspect -f '{{.Name}}' "$id")"
    touch "$OUT/failed"
  fi
done
echo "finished in $((SECONDS - began))s"
[[ ! -e "$OUT/failed" ]]
