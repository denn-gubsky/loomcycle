#!/usr/bin/env bash
# with-pg-servers.sh N VAR[,VAR...] CMD... — runs CMD with N throwaway Postgres
# servers (pgvector, data in memory), one for each process of test-procs.sh.
#
# One server each, not one database each: SQL Memory's scopes are login roles,
# which belong to the whole server, and some tests list or drop them all.
#
# TEST_PROC_ENV names a directory whose file P sets the named variables to
# process P's server. Name only what the tests need, as each turns tests on:
#   LOOMCYCLE_TEST_PG_DSN         a superuser on an empty database with pgvector
#   LOOMCYCLE_TEST_STORE_PG_DSN   the same; every store a test opens is on it
#   LOOMCYCLE_TEST_SQLMEM_PG_DSN  the SQL Memory database, as its admin role
# The file also has LOOMCYCLE_TEST_PG_CONTAINER_ADDR, for with-pgbouncer.sh.
set -euo pipefail
usage="usage: with-pg-servers.sh N VAR[,VAR...] CMD..."
n="${1:?$usage}"
vars="${2:?$usage}"
shift 2
[[ "$n" =~ ^[1-9][0-9]*$ && $# -gt 0 ]] || { echo "$usage" >&2; exit 2; }

# The image of the go-postgres job in ci.yml.
image=pgvector/pgvector:pg16@sha256:0dd3149a06e4579a0d70d8fef9945636cd514005e7237deb27f9b67886f8dc4f
tmp=$(mktemp -d)
name="lc-pg-$$"
cleanup() {
  for ((p = 0; p < n; p++)); do docker rm -f "$name-$p" >/dev/null 2>&1 || true; done
  rm -rf "$tmp"
}
trap cleanup EXIT
trap 'exit 130' INT TERM HUP

for ((p = 0; p < n; p++)); do
  # Nothing here outlives the command, so nothing waits for a flush.
  docker run -d --rm --name "$name-$p" -p 127.0.0.1::5432 --shm-size=256m \
    -e POSTGRES_USER=loomcycle -e POSTGRES_PASSWORD=loomcycle -e POSTGRES_DB=loomcycle_test \
    --tmpfs /var/lib/postgresql/data:rw,size=4g "$image" \
    -c fsync=off -c synchronous_commit=off -c full_page_writes=off -c max_connections=300 >/dev/null
done

provision() {
  local c="$name-$1" port base
  psqlc() { docker exec -i -e PGPASSWORD=loomcycle "$c" psql -h 127.0.0.1 -U loomcycle -v ON_ERROR_STOP=1 -q "$@"; }
  for _ in $(seq 1 60); do
    psqlc -d loomcycle_test -c 'SELECT 1' >/dev/null 2>&1 && break
    sleep 1
  done
  psqlc -d loomcycle_test -c 'CREATE EXTENSION vector' \
    -c "CREATE ROLE sqlmem_admin LOGIN PASSWORD 'auxpw' CREATEROLE CREATEDB" \
    -c 'CREATE DATABASE sqlmem_aux OWNER sqlmem_admin'
  psqlc -d sqlmem_aux -c 'CREATE SCHEMA sqlmem_ext' -c 'CREATE EXTENSION vector SCHEMA sqlmem_ext' \
    -c 'GRANT USAGE ON SCHEMA sqlmem_ext TO PUBLIC'
  port=$(docker port "$c" 5432/tcp | head -1 | sed 's/.*://')
  base="127.0.0.1:$port"
  echo "LOOMCYCLE_TEST_PG_CONTAINER_ADDR=$(docker inspect -f '{{.NetworkSettings.Networks.bridge.IPAddress}}' "$c"):5432" >"$tmp/$1"
  for v in ${vars//,/ }; do
    case "$v" in
      LOOMCYCLE_TEST_PG_DSN | LOOMCYCLE_TEST_STORE_PG_DSN)
        echo "$v='postgres://loomcycle:loomcycle@$base/loomcycle_test?sslmode=disable'" ;;
      LOOMCYCLE_TEST_SQLMEM_PG_DSN)
        echo "$v='postgres://sqlmem_admin:auxpw@$base/sqlmem_aux?sslmode=disable'" ;;
      *) echo "with-pg-servers.sh: unknown variable $v" >&2; return 1 ;;
    esac
  done >>"$tmp/$1"
}
pids=()
for ((p = 0; p < n; p++)); do
  provision "$p" &
  pids+=($!)
done
for pid in "${pids[@]}"; do
  wait "$pid" || { echo "with-pg-servers.sh: a server did not start" >&2; exit 1; }
done
export TEST_PROC_ENV="$tmp"
rc=0
"$@" || rc=$?
exit $rc
