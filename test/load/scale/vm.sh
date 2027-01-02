#!/usr/bin/env bash
# The runs of RFC JM's load test on one Linux machine: Postgres in a container
# of its own, the replicas and the harness beside it. See README.md.
#
#   vm.sh build            the two builds under test
#   vm.sh data             seeds a database of the old build and saves it
#   vm.sh 1 … vm.sh 9      one run of the plan; each starts from the saved data
#   vm.sh clean            removes what this script made
#
# SHORT=1 shrinks the data and the times: a check of this script, no result.
# Memory is not judged then.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../../.." && pwd)"
DIR="${SCALE_DIR:-$HOME/loomcycle-scale}"
OLD_COMMIT="${OLD_COMMIT:-fa0439ab6}" # RFC JM's phase 1 and no later one
PG_IMAGE="pgvector/pgvector:pg16@sha256:0dd3149a06e4579a0d70d8fef9945636cd514005e7237deb27f9b67886f8dc4f"
BOUNCER_IMAGE="alpine:3.22@sha256:49340b346798875b5592e5d420241f2f9cfba5f47e62ebb1446a1b34734e898f"
NAME=loomcycle-scale PG_PORT="${PG_PORT:-15490}"
SHORT="${SHORT:-}"
OLD="$DIR/loomcycle-old" NEW="$DIR/loomcycle-new"
export SCALE_RESULTS="$DIR/results"
# Postgres's WAL is kept in memory where there is a /dev/shm. Every commit waits
# for it, and a virtual machine's disk may stall for most of a second now and
# then, which would be measured as loomcycle's delay. A directory and not a
# container's own tmpfs, which would be empty after run 4 restarts Postgres.
WAL=""
[ ! -d /dev/shm ] || WAL="/dev/shm/$NAME/wal"
mkdir -p "$SCALE_RESULTS"

die() { echo "vm.sh: $*" >&2; exit 1; }
say() { echo "$(date +%H:%M:%S) $*" >&2; }

# The password guards a database of generated rows on this machine's loopback.
MAIN="postgres://postgres:scale@127.0.0.1:$PG_PORT/main?sslmode=disable"
AUX="postgres://postgres:scale@127.0.0.1:$PG_PORT/aux?sslmode=disable"

# long LONG SHORT: the time or amount to use.
long() { if [ -n "$SHORT" ]; then echo "$2"; else echo "$1"; fi; }

pg_sql() { docker exec -i "$NAME" psql -U postgres -v ON_ERROR_STOP=1 -q "$@"; }

pg_stop() { docker rm -f "$NAME" "$NAME-pooler" >/dev/null 2>&1 || true; }

# wal_dir makes the WAL's directory in one only this user can enter. Everyone may
# write to /dev/shm, and root in a container empties the WAL: a link somebody
# else left under this name would have it empty another directory.
wal_dir() {
    [ -n "$WAL" ] || return 0
    local own="${WAL%/*}"
    mkdir -m 700 "$own" 2>/dev/null || true
    [ ! -L "$own" ] && [ -d "$own" ] && [ -O "$own" ] || die "$own is not a directory of this user's; remove it first"
    chmod 700 "$own"
    mkdir -p "$WAL"
}

# wal_drop removes the WAL, whose files are not this user's.
wal_drop() {
    [ -n "$WAL" ] || return 0
    wal_dir
    docker run --rm -v "${WAL%/*}:/own" "$PG_IMAGE" rm -rf /own/wal
    rmdir "${WAL%/*}"
}

# pg_start CONNECTIONS, on the volume this script works with.
pg_start() {
    docker rm -f "$NAME" >/dev/null 2>&1 || true
    wal_dir
    # Parallel workers share maintenance_work_mem there: 1 GB is too little to
    # vacuum 50M events.
    docker run -d --name "$NAME" -p "127.0.0.1:$PG_PORT:5432" --shm-size 4g \
        -e POSTGRES_PASSWORD=scale -v "$NAME-data:/var/lib/postgresql/data" \
        ${WAL:+-v "$WAL:/wal" -e POSTGRES_INITDB_WALDIR=/wal} "$PG_IMAGE" \
        -c max_connections="$1" -c shared_buffers="$(long 8GB 256MB)" -c effective_cache_size="$(long 20GB 1GB)" \
        -c max_wal_size="$(long 8GB 1GB)" -c checkpoint_timeout=15min -c random_page_cost=1.1 \
        -c maintenance_work_mem="$(long 2GB 128MB)" -c max_locks_per_transaction=256 >/dev/null
    local n
    for ((n = 0; n < 120; n++)); do
        # Over TCP: the image's first start listens on its socket before it is ready.
        docker exec "$NAME" pg_isready -q -h 127.0.0.1 -U postgres >/dev/null 2>&1 && return
        [ "$(docker inspect -f '{{.State.Running}}' "$NAME")" = true ] || break
        sleep 1
    done
    docker logs --tail 20 "$NAME" >&2
    die "Postgres did not start"
}

# copy FROM TO: one volume over another, with Postgres stopped cleanly. Saved
# data holds its WAL; the data in use has a link to it.
copy() {
    docker volume inspect "$1" >/dev/null 2>&1 || die "there is no saved data $1; run the steps before this one first"
    docker stop -t 300 "$NAME" >/dev/null 2>&1 || true
    docker rm -f "$NAME" >/dev/null 2>&1 || true
    docker volume rm -f "$2" >/dev/null
    wal_dir
    docker run --rm -v "$1:/from:ro" -v "$2:/to" ${WAL:+-v "$WAL:/wal"} "$PG_IMAGE" sh -ec '
        cp -a /from/. /to/
        if [ -L /from/pg_wal ]; then
            rm /to/pg_wal
            cp -a /wal /to/pg_wal
        elif [ -d /wal ]; then
            find /wal -mindepth 1 -delete
            cp -a /to/pg_wal/. /wal/
            rm -r /to/pg_wal
            ln -s /wal /to/pg_wal
        fi'
}
save() { say "saving the data as $1"; copy "$NAME-data" "$NAME-$1"; }
restore() { say "restoring the data $1"; copy "$NAME-$1" "$NAME-data"; pg_start "$2"; }

need_builds() { [ -x "$OLD" ] && [ -x "$NEW" ] || die "run \"vm.sh build\" first"; }

build() {
    local tree="$DIR/old-tree"
    (cd "$ROOT" && go build -o "$NEW" ./cmd/loomcycle)
    rm -rf "$tree" && mkdir -p "$tree"
    (cd "$ROOT" && git archive "$OLD_COMMIT") | tar -x -C "$tree"
    # Two later fixes, without which that commit cannot carry the load: its mock
    # writes documents with a call the tool refuses, and four users who make
    # their first document at once freeze a replica's documents for 10 minutes.
    (cd "$tree" && patch -s -p1 <"$HERE/baseline.patch")
    (cd "$tree" && go build -o "$OLD" ./cmd/loomcycle)
    rm -rf "$tree"
    say "old: $OLD_COMMIT; new: $(cd "$ROOT" && git rev-parse --short HEAD)"
}

data() {
    need_builds
    pg_stop
    docker volume rm -f "$NAME-data" >/dev/null
    wal_drop
    pg_start 400
    pg_sql -c "CREATE DATABASE main" -c "CREATE DATABASE aux"
    pg_sql -d aux -c "CREATE EXTENSION IF NOT EXISTS vector"
    LOOMCYCLE_PG_DSN="$MAIN" "$OLD" migrate up
    (cd "$ROOT" && LOOMCYCLE_PG_DSN="$MAIN" go run ./test/load/scale seed --users "$USERS" --chats "$(long 200000 2000)")
    harness 1 "$OLD" --max-runs 50 -- --seed-documents "$(long 2000 20)"
    save old
}

# harness REPLICAS BIN run.sh's flags -- the harness's flags
harness() {
    local replicas="$1" bin="$2"
    shift 2
    LOOMCYCLE_PG_DSN="${POOLED:-$MAIN}" LOOMCYCLE_SQLMEM_PG_DSN="$AUX" \
        "$HERE/run.sh" --replicas "$replicas" --bin "$bin" --postgres-container "$NAME" "$@" --users "$USERS"
}

# load: the harness's flags every run has.
USERS="$(long 10000 1000)"
LOAD=(--sign-in --ramp "$(long 2m 3s)" --sample "$(long 10s 1s)" --turn-timeout "$(long 3m 60s)")
[ -z "$SHORT" ] || export LOOMCYCLE_MOCK_STREAM_TOKENS=40

# stalled USERS: 5% of them stop reading, at least one.
stalled() { echo $((($1 + 19) / 20)); }

# warm REPLICAS BIN flags…: five minutes at 50 users, to find a wrong setting
# before the long run does.
warm() {
    local replicas="$1" bin="$2"
    shift 2
    say "warming up"
    harness "$replicas" "$bin" "$@" -- "${LOAD[@]}" --runs "$(long 50 10)" --duration "$(long 5m 5s)" ||
        die "the warm-up failed; the run was not started"
}

# users: N, the most users at which run 3 passes.
users() { [ -n "${N:-}" ] || die "set N to the most users at which run 3 passed"; echo "$N"; }

pooler() {
    docker rm -f "$NAME-pooler" >/dev/null 2>&1 || true
    docker run -d --name "$NAME-pooler" --add-host host.docker.internal:host-gateway --link "$NAME:db" \
        -p "127.0.0.1:$((PG_PORT + 1)):6432" --ulimit nofile=65536:65536 \
        -e USERS='"postgres" "scale"' -e INI="[databases]
* = host=db port=5432 auth_user=postgres
[pgbouncer]
listen_addr = 0.0.0.0
listen_port = 6432
auth_type = scram-sha-256
auth_file = /tmp/users
pool_mode = transaction
default_pool_size = 80
max_client_conn = 2000
ignore_startup_parameters = extra_float_digits
max_prepared_statements = 200" \
        "$BOUNCER_IMAGE" \
        sh -c 'apk add -q --no-cache pgbouncer && printf "%s\n" "$INI" > /tmp/b.ini && printf "%s\n" "$USERS" > /tmp/users && exec su -s /bin/sh nobody -c "exec pgbouncer /tmp/b.ini"' >/dev/null
    local n
    for ((n = 0; n < 60; n++)); do
        docker logs "$NAME-pooler" 2>&1 | grep -q 'process up' && return
        sleep 1
    done
    docker logs --tail 20 "$NAME-pooler" >&2
    die "PgBouncer did not start"
}

run() {
    local n set
    need_builds
    case "$1" in
        1) # the baseline, step by step
            restore old 1600
            set=(--max-runs 500)
            warm 2 "$OLD" "${set[@]}"
            harness 2 "$OLD" "${set[@]}" -- "${LOAD[@]}" --steps "$(long 100,200,350,500 10,20)" --duration "$(long 8m 8s)" --idle "$(long 300 10)" --stalled "$(long 25 1)"
            ;;
        2) # the migrations on the full database, and the data of every later run
            restore old 400
            say "migrate up"
            time LOOMCYCLE_PG_DSN="$MAIN" "$NEW" migrate up
            say "migrate online"
            time LOOMCYCLE_PG_DSN="$MAIN" "$NEW" migrate online
            LOOMCYCLE_PG_DSN="$MAIN" "$NEW" migrate status | tail -5
            save new
            ;;
        3) # the gain over run 1, and N
            restore new 400
            set=(--lease --max-runs 500 --pool 80 --sqlmem-pool 48)
            warm 2 "$NEW" "${set[@]}"
            harness 2 "$NEW" "${set[@]}" -- "${LOAD[@]}" --steps "$(long 100,200,350,500,750,1000 10,20)" --duration "$(long 8m 8s)" --idle "$(long 300 10)" --stalled "$(long 25 1)"
            ;;
        4) # the RFC's first load, then what may go wrong
            n="$(users)"
            restore new 400
            set=(--lease --max-runs 500 --pool 80 --sqlmem-pool 48)
            warm 2 "$NEW" "${set[@]}"
            # Measuring begins after the sign-in and the ramp, some 3 minutes in.
            harness 2 "$NEW" "${set[@]}" --retention-after "$(long 143m 60s)" --disturb "kill@$(long 120m 37s),postgres@$(long 130m 80s)" -- \
                "${LOAD[@]}" --runs "$n" --duration "$(long 2h 35s)" --then "$(long 30m 90s)" --memory-flat-after "$(long 1h 0)" \
                --idle "$(long 3000 10)" --stalled "$(stalled "$n")" --replicas-may-die 3
            ;;
        5) # 2,000 runs at once, writing a tenth of the text
            restore new 400
            set=(--lease --max-runs 700 --pool 40 --sqlmem-pool 24)
            export LOOMCYCLE_MOCK_STREAM_TOKENS="$(long 50 20)" LOOMCYCLE_MOCK_STREAM_RATE="$(long 2 4)"
            warm 4 "$NEW" "${set[@]}"
            harness 4 "$NEW" "${set[@]}" -- "${LOAD[@]}" --runs "$(long 2000 40)" --duration "$(long 30m 35s)" --idle "$(long 3000 10)" --stalled "$(long 100 2)" \
                --max-ttft-p95 1h --max-gap-p99 1h --memory-flat-after "$(long 10m 0)"
            ;;
        6) # six replicas within the connection budget
            restore new 400
            set=(--lease --max-runs 100 --pool 27 --sqlmem-pool 16)
            warm 6 "$NEW" "${set[@]}"
            harness 6 "$NEW" "${set[@]}" -- "${LOAD[@]}" --runs "$(long 200 20)" --duration "$(long 30m 15s)" --idle "$(long 300 10)" --stalled "$(long 10 1)"
            ;;
        7) # more users than slots: whose turn is it
            n="$(users)"
            restore new 400
            set=(--lease --max-runs "$(((n + 7) / 8))" --pool 40 --sqlmem-pool 24)
            warm 4 "$NEW" --lease --max-runs 100 --pool 40 --sqlmem-pool 24
            # Every turn queues, so the time to the first token is not judged.
            harness 4 "$NEW" "${set[@]}" -- "${LOAD[@]}" --runs "$n" --duration "$(long 30m 20s)" --max-ttft-p95 1h
            ;;
        8) # from the old build to the new, one replica at a time
            restore old 1600
            set=(--max-runs 300)
            warm 2 "$OLD" "${set[@]}"
            harness 2 "$OLD" "${set[@]}" --disturb "replace=$NEW@$(long 10m 5s)" -- "${LOAD[@]}" --runs "$(long 200 20)" --duration "$(long 45m 85s)" \
                --idle "$(long 300 10)" --stalled "$(long 10 1)" --replicas-may-die 2
            ;;
        9) # behind PgBouncer
            restore new 400
            pooler
            export LOOMCYCLE_PG_DIRECT_DSN="$MAIN"
            POOLED="postgres://postgres:scale@127.0.0.1:$((PG_PORT + 1))/main?sslmode=disable"
            set=(--lease --max-runs 500 --pool 80 --sqlmem-pool 48)
            warm 2 "$NEW" "${set[@]}"
            harness 2 "$NEW" "${set[@]}" -- "${LOAD[@]}" --runs "$(long 200 20)" --duration "$(long 30m 15s)" --idle "$(long 300 10)" --stalled "$(long 10 1)"
            ;;
    esac
}

clean() {
    pg_stop
    docker volume rm -f "$NAME-data" "$NAME-old" "$NAME-new" >/dev/null
    wal_drop
    rm -f "$OLD" "$NEW"
    say "removed; the results stay in $SCALE_RESULTS"
}

case "${1:-}" in
    build | data | clean) "$1" ;;
    [1-9]) run "$1" ;;
    *) sed -n '2,13s/^# \{0,1\}//p' "$0"; exit 2 ;;
esac
