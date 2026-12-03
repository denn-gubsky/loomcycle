# test/runtime/lib/ports.sh — boot a loomcycle server for a runtime suite on a
# port no other process holds. Sourced, not run.
#
# Why: CI runs several jobs at once on one self-hosted VM, in one network
# namespace. A suite that boots on a fixed port collides with another job's
# suite on the same port: its server fails to bind (or, worse, its health poll
# is answered by the other job's server) and a later step fails with an empty
# response. So a suite picks a free port per run, and because the server binds
# it itself some time after the pick, a boot that finds the address taken is
# retried on a fresh port.
#
# Usage:
#   start_server() {          # starts loomcycle in the background on $PORT,
#     ... LOOMCYCLE_LISTEN_ADDR="127.0.0.1:$PORT" ./bin/loomcycle ... > "$LOG" 2>&1 &
#     PID=$!                  # PID must be the server process itself
#   }
#   boot_on_free_port "$LOG" start_server [WPORT ...] || exit 1
#
# boot_on_free_port sets PORT, BASE (http://127.0.0.1:$PORT) and every extra
# variable named after the start function to a fresh free port before each
# attempt, so anything the start function derives from them (a config file
# naming a worker endpoint port) must be written inside it. The server is ready
# when /healthz answers on PORT AND the process listening there is PID (or a
# child of it): a health answer alone could come from another job's server that
# took the port after the pick. Requires python3; uses ss (Linux) or lsof
# (macOS) to see who listens.

# BOOT_ATTEMPTS: how many ports to try before giving up. BOOT_TIMEOUT_S: how
# long one attempt may take to become ready.
: "${BOOT_ATTEMPTS:=5}"
: "${BOOT_TIMEOUT_S:=30}"

# free_port prints a TCP port on 127.0.0.1 that nothing listens on now. The
# kernel picks it from the ephemeral range, which the old fixed ports
# (18xxx) are outside of, so a suite cannot land on another suite's old port.
free_port() {
  python3 -I -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1]); s.close()'
}

# port_listener_pids prints the pids listening on TCP port $1, one per line.
# Returns 2 when it cannot tell: neither ss nor lsof is available, or ss lists
# the listener without its process (no permission to see it).
port_listener_pids() {
  if command -v ss >/dev/null 2>&1; then
    local out
    out=$(ss -Hltnp "sport = :$1" 2>/dev/null) || true
    [[ -n "$out" ]] && ! grep -q 'pid=' <<<"$out" && return 2
    { grep -o 'pid=[0-9]*' <<<"$out" || true; } | cut -d= -f2 | sort -u
  elif command -v lsof >/dev/null 2>&1; then
    { lsof -nP -iTCP:"$1" -sTCP:LISTEN -t 2>/dev/null || true; } | sort -u
  else
    return 2
  fi
}

# port_held_by succeeds when TCP port $1 is listened on by pid $2 or one of its
# children. Without ss or lsof it cannot tell and succeeds, so the health
# answer alone decides (the old behaviour).
port_held_by() {
  local pids p rc=0
  # Callers run under pipefail; only the explicit 2 means "cannot tell".
  pids=$(port_listener_pids "$1") || rc=$?
  [[ "$rc" == 2 ]] && return 0
  for p in $pids; do
    [[ "$p" == "$2" ]] && return 0
    [[ "$(ps -o ppid= -p "$p" 2>/dev/null | tr -d ' ')" == "$2" ]] && return 0
  done
  return 1
}

# boot_on_free_port LOG START_FN [PORT_VAR ...] — see the file comment.
boot_on_free_port() {
  local log="$1" start="$2"; shift 2
  local attempt v offset deadline
  for attempt in $(seq 1 "$BOOT_ATTEMPTS"); do
    PORT=$(free_port)
    for v in "$@"; do printf -v "$v" '%s' "$(free_port)"; done
    BASE="http://127.0.0.1:$PORT"
    # The start function may append to LOG (a suite that reboots keeps one
    # log); only what this attempt wrote decides whether it lost the port.
    offset=0
    [[ -f "$log" ]] && offset=$(wc -c < "$log" | tr -d ' ')
    "$start"
    deadline=$((SECONDS + BOOT_TIMEOUT_S))
    while :; do
      if ! kill -0 "$PID" 2>/dev/null; then
        wait "$PID" 2>/dev/null || true
        if tail -c +"$((offset + 1))" "$log" 2>/dev/null | grep -q "address already in use"; then
          echo "      boot attempt $attempt: a port was taken after the pick; retrying on a fresh port"
          break
        fi
        echo "boot failed:"; cat "$log"; return 1
      fi
      if curl -fsS -m 2 "$BASE/healthz" >/dev/null 2>&1 && port_held_by "$PORT" "$PID"; then
        return 0
      fi
      if (( SECONDS >= deadline )); then
        echo "not ready after ${BOOT_TIMEOUT_S}s on port $PORT:"; cat "$log"
        kill "$PID" 2>/dev/null || true; wait "$PID" 2>/dev/null || true
        return 1
      fi
      sleep 0.2
    done
  done
  echo "boot failed: every one of $BOOT_ATTEMPTS ports was taken before the server bound it"
  return 1
}
