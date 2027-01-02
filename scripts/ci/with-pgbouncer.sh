#!/usr/bin/env bash
# with-pgbouncer.sh CMD... — runs CMD with a PgBouncer in transaction mode in
# front of the server LOOMCYCLE_TEST_PG_DSN names, and its address in
# LOOMCYCLE_TEST_PG_POOLER_DSN. Any database of that server is reachable
# through it, as any role with a password: the DSN's user, a superuser, looks
# the passwords up.
#
# LOOMCYCLE_TEST_PG_CONTAINER_ADDR, host:port, is where a container reaches that
# server, for one published on the loopback only (with-pg-servers.sh): on Linux
# a container cannot reach the host's loopback.
set -euo pipefail
[ $# -gt 0 ] || { echo "usage: with-pgbouncer.sh CMD..." >&2; exit 2; }
: "${LOOMCYCLE_TEST_PG_DSN:?}"

re='^postgres(ql)?://([^:@/]+):([^@/]*)@([^:/]+):([0-9]+)/([^?]+)(\?.*)?$'
[[ $LOOMCYCLE_TEST_PG_DSN =~ $re ]] || { echo "with-pgbouncer.sh: want postgres://user:password@host:port/db" >&2; exit 2; }
user=${BASH_REMATCH[2]} password=${BASH_REMATCH[3]} host=${BASH_REMATCH[4]} port=${BASH_REMATCH[5]} db=${BASH_REMATCH[6]}
case $host in 127.0.0.1 | localhost) host=host.docker.internal ;; esac
if [ -n "${LOOMCYCLE_TEST_PG_CONTAINER_ADDR:-}" ]; then
  host=${LOOMCYCLE_TEST_PG_CONTAINER_ADDR%:*} port=${LOOMCYCLE_TEST_PG_CONTAINER_ADDR##*:}
fi

name="lc-pgbouncer-$$"
trap 'docker rm -f "$name" >/dev/null 2>&1 || true' EXIT
trap 'exit 130' INT TERM HUP
docker run -d --rm --name "$name" --add-host host.docker.internal:host-gateway -p 127.0.0.1::6432 \
  -e USERS="\"$user\" \"$password\"" -e INI="[databases]
* = host=$host port=$port auth_user=$user
[pgbouncer]
listen_addr = 0.0.0.0
listen_port = 6432
auth_type = scram-sha-256
auth_file = /tmp/users
pool_mode = transaction
default_pool_size = 12
max_client_conn = 2000
server_idle_timeout = 5
max_prepared_statements = 200" \
  alpine:3.22@sha256:49340b346798875b5592e5d420241f2f9cfba5f47e62ebb1446a1b34734e898f \
  sh -c 'for _ in 1 2 3; do apk add -q --no-cache pgbouncer && break; sleep 2; done; command -v pgbouncer >/dev/null && printf "%s\n" "$INI" > /tmp/b.ini && printf "%s\n" "$USERS" > /tmp/users && exec su -s /bin/sh nobody -c "exec pgbouncer /tmp/b.ini"' >/dev/null

for _ in $(seq 1 60); do
  docker logs "$name" 2>&1 | grep -q 'process up' && break
  docker inspect "$name" >/dev/null 2>&1 || { echo "with-pgbouncer.sh: PgBouncer did not start" >&2; exit 1; }
  sleep 1
done
docker logs "$name" 2>&1 | grep -q 'process up' || { echo "with-pgbouncer.sh: PgBouncer is not up after 60 s" >&2; docker logs "$name" >&2; exit 1; }
bport=$(docker port "$name" 6432/tcp | head -1 | sed 's/.*://')
export LOOMCYCLE_TEST_PG_POOLER_DSN="postgres://$user:$password@127.0.0.1:$bport/$db?sslmode=disable"
echo "with-pgbouncer.sh: PgBouncer in transaction mode on 127.0.0.1:$bport" >&2

rc=0
"$@" || rc=$?
exit $rc
