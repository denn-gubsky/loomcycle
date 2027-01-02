#!/usr/bin/env bash
# Starts replicas of this checkout's loomcycle on one Postgres and runs the
# scale harness against them. See README.md.
#
#   LOOMCYCLE_PG_DSN=… LOOMCYCLE_SQLMEM_PG_DSN=… ./run.sh --replicas 2 -- --runs 500 --duration 2h
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../../.." && pwd)"
REPLICAS=1 PORT=18900 POOL="" RUNS_CAP=200
while [ $# -gt 0 ]; do
    case "$1" in
        --replicas) REPLICAS="$2"; shift 2 ;;
        --port) PORT="$2"; shift 2 ;;
        --pool) POOL="$2"; shift 2 ;;
        --max-runs) RUNS_CAP="$2"; shift 2 ;;
        --) shift; break ;;
        *) echo "run.sh: unknown flag $1 (the harness's own flags go after --)" >&2; exit 2 ;;
    esac
done
: "${LOOMCYCLE_PG_DSN:?set it to an empty database this test may fill}"
: "${LOOMCYCLE_SQLMEM_PG_DSN:?set it to a second database, for the document writes}"

OUT="$HERE/results/$(date -u +%Y%m%dT%H%M%SZ)"
mkdir -p "$OUT/home"
(cd "$ROOT" && go build -o "$OUT/loomcycle" ./cmd/loomcycle && go build -o "$OUT/scale" ./test/load/scale)

LOOMCYCLE_AUTH_TOKEN="$(openssl rand -hex 32)"
export LOOMCYCLE_AUTH_TOKEN LOOMCYCLE_PG_DSN LOOMCYCLE_SQLMEM_PG_DSN
# The pool follows docs/MULTI-REPLICA.md: 1.5 connections for each run.
export LOOMCYCLE_SCALE_RUNS="$RUNS_CAP" LOOMCYCLE_SCALE_POOL="${POOL:-$((RUNS_CAP * 3 / 2))}"
export LOOMCYCLE_MOCK_ENABLED=1 LOOMCYCLE_PG_AUTOMIGRATE=1
# A server with more than one principal (--sign-in) requires the stored audit
# trail, which is signed. The key stays the same from run to run, as the
# database does; it protects nothing but this test's data.
LOOMCYCLE_SECRET_KEY="${LOOMCYCLE_SECRET_KEY:-$(printf 'loomcycle scale test' | openssl dgst -sha256 -binary | openssl base64)}"
export LOOMCYCLE_AUDIT_STORE=1 LOOMCYCLE_SECRET_KEY
export LOOMCYCLE_MOCK_STREAM_TOKENS="${LOOMCYCLE_MOCK_STREAM_TOKENS:-500}"
export LOOMCYCLE_MOCK_STREAM_RATE="${LOOMCYCLE_MOCK_STREAM_RATE:-20}"
export HOME="$OUT/home" # no config of the person running it

PIDS=()
cleanup() {
    for p in "${PIDS[@]:-}"; do [ -n "$p" ] && kill -INT "$p" 2>/dev/null || true; done
    wait 2>/dev/null || true
}
trap cleanup EXIT

URLS=""
for ((i = 1; i <= REPLICAS; i++)); do
    addr="127.0.0.1:$((PORT + i))"
    replica=""
    [ "$REPLICAS" -gt 1 ] && replica="scale-$i"
    mkdir -p "$OUT/data-$i"
    LOOMCYCLE_LISTEN_ADDR="$addr" LOOMCYCLE_REPLICA_ID="$replica" LOOMCYCLE_DATA_DIR="$OUT/data-$i" \
        "$OUT/loomcycle" --config "$HERE/loomcycle.scale.yaml" >"$OUT/replica-$i.log" 2>&1 &
    PIDS+=($!)
    # One at a time: the first applies the migrations.
    for ((n = 0; ; n++)); do
        curl -fsS -m 2 "http://$addr/healthz" >/dev/null 2>&1 && break
        if [ "$n" -ge 120 ] || ! kill -0 "${PIDS[$((i - 1))]}" 2>/dev/null; then
            echo "run.sh: replica $i did not start; $OUT/replica-$i.log ends:" >&2
            tail -20 "$OUT/replica-$i.log" >&2
            exit 1
        fi
        sleep 0.5
    done
    URLS="$URLS${URLS:+,}http://$addr"
done

"$OUT/scale" --base-url "$URLS" --out "$OUT" --tokens "$LOOMCYCLE_MOCK_STREAM_TOKENS" "$@"
