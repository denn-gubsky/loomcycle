#!/usr/bin/env bash
# Starts replicas of loomcycle on one Postgres, runs the scale harness against
# them, and can break things while it runs. See README.md.
#
#   LOOMCYCLE_PG_DSN=… LOOMCYCLE_SQLMEM_PG_DSN=… ./run.sh --replicas 2 -- --runs 500 --duration 2h
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../../.." && pwd)"
REPLICAS=1 PORT=18900 POOL="" RUNS_CAP=200 BIN="" LEASE="" SQLMEM_POOL=64 PG_CONTAINER="" DISTURB="" RETENTION=""
while [ $# -gt 0 ]; do
    case "$1" in
        --replicas) REPLICAS="$2"; shift 2 ;;
        --port) PORT="$2"; shift 2 ;;
        --pool) POOL="$2"; shift 2 ;;
        --max-runs) RUNS_CAP="$2"; shift 2 ;;
        --bin) BIN="$(cd "$(dirname "$2")" && pwd)/$(basename "$2")"; shift 2 ;;
        --lease) LEASE=1; shift ;;
        --sqlmem-pool) SQLMEM_POOL="$2"; shift 2 ;;
        --postgres-container) PG_CONTAINER="$2"; shift 2 ;;
        --disturb) DISTURB="$2"; shift 2 ;;
        --retention-after) RETENTION="$2"; shift 2 ;;
        --) shift; break ;;
        *) echo "run.sh: unknown flag $1 (the harness's own flags go after --)" >&2; exit 2 ;;
    esac
done
: "${LOOMCYCLE_PG_DSN:?set it to a database this test may fill}"
: "${LOOMCYCLE_SQLMEM_PG_DSN:?set it to a second database, for the document writes}"

# seconds 90s|15m|2h|40
seconds() {
    case "$1" in
        *h) echo $((${1%h} * 3600)) ;;
        *m) echo $((${1%m} * 60)) ;;
        *) echo $((${1%s})) ;;
    esac
}

# Checked before anything starts: a typo must not show after two hours.
for d in ${DISTURB//,/ }; do
    what="${d%%@*}" when="${d#*@}"
    [ "$what" != "$d" ] && seconds "$when" >/dev/null 2>&1 || { echo "run.sh: --disturb takes what@when, not $d" >&2; exit 2; }
    case "$what" in
        kill) [ "$REPLICAS" -gt 1 ] || { echo "run.sh: --disturb kill needs --replicas 2 or more" >&2; exit 2; } ;;
        postgres) [ -n "$PG_CONTAINER" ] || { echo "run.sh: --disturb postgres needs --postgres-container" >&2; exit 2; } ;;
        replace=*) [ -x "${what#replace=}" ] || { echo "run.sh: ${what#replace=} is not a program" >&2; exit 2; } ;;
        *) echo "run.sh: --disturb knows kill, postgres and replace=PATH, not $what" >&2; exit 2 ;;
    esac
done

# Each chat held open is a socket on both sides.
ulimit -n 65536 2>/dev/null || ulimit -n "$(ulimit -Hn)" 2>/dev/null || true
[ "$(ulimit -n)" = unlimited ] || [ "$(ulimit -n)" -ge 16384 ] || echo "run.sh: only $(ulimit -n) open files for each process; thousands of idle chats need 16384" >&2

OUT="${SCALE_RESULTS:-$HERE/results}/$(date -u +%Y%m%dT%H%M%SZ)"
mkdir -p "$OUT/home"
[ -n "$BIN" ] || { BIN="$OUT/loomcycle"; (cd "$ROOT" && go build -o "$BIN" ./cmd/loomcycle); }
(cd "$ROOT" && go build -o "$OUT/scale" ./test/load/scale)

# named DSN NAME: the connection string with an application_name, by which the
# harness tells connections apart.
named() {
    case "$1" in
        *application_name=*) echo "$1" ;;
        *\?*) echo "$1&application_name=$2" ;;
        *) echo "$1?application_name=$2" ;;
    esac
}
if [ -n "$LEASE" ] || [ -n "${LOOMCYCLE_PG_DIRECT_DSN:-}" ]; then # an older build has no direct connection
    LOOMCYCLE_PG_DIRECT_DSN="$(named "${LOOMCYCLE_PG_DIRECT_DSN:-$LOOMCYCLE_PG_DSN}" direct)"
    export LOOMCYCLE_PG_DIRECT_DSN
fi
LOOMCYCLE_PG_DSN="$(named "$LOOMCYCLE_PG_DSN" main)"
LOOMCYCLE_SQLMEM_PG_DSN="$(named "$LOOMCYCLE_SQLMEM_PG_DSN" sqlmem)"
LOOMCYCLE_AUTH_TOKEN="$(openssl rand -hex 32)"
export LOOMCYCLE_AUTH_TOKEN LOOMCYCLE_PG_DSN LOOMCYCLE_SQLMEM_PG_DSN
# In the advisory mode the pool follows docs/MULTI-REPLICA.md: 1.5 connections
# for each run.
export LOOMCYCLE_SCALE_RUNS="$RUNS_CAP" LOOMCYCLE_SCALE_POOL="${POOL:-$((RUNS_CAP * 3 / 2))}" LOOMCYCLE_SCALE_SQLMEM_POOL="$SQLMEM_POOL"
export LOOMCYCLE_MOCK_ENABLED=1 LOOMCYCLE_PG_AUTOMIGRATE=1
export LOOMCYCLE_INTERACTIVE_IDLE_TIMEOUT=0 # by default an idle chat ends after an hour
# A server with more than one principal (--sign-in) requires the stored audit
# trail, which is signed. The key stays the same from run to run, as the
# database does; it protects nothing but this test's data.
LOOMCYCLE_SECRET_KEY="${LOOMCYCLE_SECRET_KEY:-$(printf 'loomcycle scale test' | openssl dgst -sha256 -binary | openssl base64)}"
export LOOMCYCLE_AUDIT_STORE=1 LOOMCYCLE_SECRET_KEY
export LOOMCYCLE_MOCK_STREAM_TOKENS="${LOOMCYCLE_MOCK_STREAM_TOKENS:-500}"
export LOOMCYCLE_MOCK_STREAM_RATE="${LOOMCYCLE_MOCK_STREAM_RATE:-20}"
export HOME="$OUT/home" # no config of the person running it

CONFIGS=(--config "$HERE/loomcycle.scale.yaml")
[ -z "$LEASE" ] || CONFIGS+=(--config "$HERE/loomcycle.lease.yaml")
if [ -n "$RETENTION" ]; then
    export LOOMCYCLE_SCALE_RETENTION="$RETENTION"
    CONFIGS+=(--config "$HERE/loomcycle.retention.yaml")
fi

say() { echo "$(date -u +%H:%M:%S) $*" | tee -a "$OUT/disturbances.log" >&2; }

# start I BIN: starts replica I and waits until it answers.
start() {
    local i="$1" addr="127.0.0.1:$((PORT + $1))" replica="" pid n
    [ "$REPLICAS" -gt 1 ] && replica="scale-$i"
    mkdir -p "$OUT/data-$i"
    LOOMCYCLE_LISTEN_ADDR="$addr" LOOMCYCLE_REPLICA_ID="$replica" LOOMCYCLE_DATA_DIR="$OUT/data-$i" \
        "$2" "${CONFIGS[@]}" >>"$OUT/replica-$i.log" 2>&1 &
    pid=$!
    echo "$pid" >"$OUT/replica-$i.pid"
    for ((n = 0; ; n++)); do
        curl -fsS -m 2 "http://$addr/healthz" >/dev/null 2>&1 && return
        if [ "$n" -ge 240 ] || ! kill -0 "$pid" 2>/dev/null; then
            echo "run.sh: replica $i did not start; $OUT/replica-$i.log ends:" >&2
            tail -20 "$OUT/replica-$i.log" >&2
            return 1
        fi
        sleep 0.5
    done
}

# stop I SIGNAL: ends replica I and waits until it is gone. One that takes over
# 30 s is killed, as a container's supervisor would.
stop() {
    local pid n
    pid="$(cat "$OUT/replica-$1.pid" 2>/dev/null)" || return 0
    kill "-$2" "$pid" 2>/dev/null || return 0
    for ((n = 0; n < 150; n++)); do
        kill -0 "$pid" 2>/dev/null || return 0
        sleep 0.2
    done
    say "replica $1 did not stop within 30 s: killing it"
    kill -KILL "$pid" 2>/dev/null || true
    while kill -0 "$pid" 2>/dev/null; do sleep 0.2; done
}

disturb() {
    local began d what left i
    until [ -e "$OUT/measuring" ]; do sleep 1; done
    began=$(date +%s)
    for d in ${DISTURB//,/ }; do
        what="${d%%@*}"
        left=$((began + $(seconds "${d#*@}") - $(date +%s)))
        [ "$left" -le 0 ] || sleep "$left"
        case "$what" in
            kill)
                say "killing replica $REPLICAS"
                stop "$REPLICAS" KILL
                sleep 30
                start "$REPLICAS" "$BIN" && say "replica $REPLICAS is back"
                ;;
            postgres)
                say "restarting Postgres"
                docker restart -t 60 "$PG_CONTAINER" >/dev/null && say "Postgres restarted"
                ;;
            replace=*)
                for ((i = 1; i <= REPLICAS; i++)); do
                    say "replacing replica $i"
                    stop "$i" TERM
                    start "$i" "${what#replace=}" || { say "the new build did not start"; return 1; }
                    say "replica $i runs ${what#replace=}"
                    sleep 30
                done
                ;;
        esac
    done
}

DISTURBER=""
cleanup() {
    [ -z "$DISTURBER" ] || kill "$DISTURBER" 2>/dev/null || true
    for ((i = 1; i <= REPLICAS; i++)); do stop "$i" INT; done
    wait 2>/dev/null || true
}
trap cleanup EXIT

URLS="" LOGS="" CPU=""
for ((i = 1; i <= REPLICAS; i++)); do
    start "$i" "$BIN" || exit 1 # one at a time: the first applies the migrations
    URLS="$URLS${URLS:+,}http://127.0.0.1:$((PORT + i))"
    LOGS="$LOGS${LOGS:+,}$OUT/replica-$i.log"
    CPU="$CPU${CPU:+,}replicas=$OUT/replica-$i.pid"
done
if [ -n "$PG_CONTAINER" ]; then
    # Its cgroup, where this machine can see it: Docker Desktop's cannot be.
    group="$(cut -d: -f3 "/proc/$(docker inspect -f '{{.State.Pid}}' "$PG_CONTAINER")/cgroup" 2>/dev/null || true)"
    [ -r "/sys/fs/cgroup$group/cpu.stat" ] && [ -n "$group" ] && CPU="$CPU,postgres=/sys/fs/cgroup$group/cpu.stat"
fi
[ -z "$DISTURB" ] || { disturb & DISTURBER=$!; }

"$OUT/scale" --base-url "$URLS" --out "$OUT" --tokens "$LOOMCYCLE_MOCK_STREAM_TOKENS" --logs "$LOGS" --cpu "$CPU" "$@"
