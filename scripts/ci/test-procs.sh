#!/usr/bin/env bash
# Runs one package's tests in several processes at once.
#
#   test-procs.sh PROCS PACKAGE I/N [go test build flags...]
#
# The tests of a package run one after another, mostly waiting, so one process
# leaves most of a runner idle. Separate processes share no Go state (package
# variables, environment, working directory), so tests that could not run with
# t.Parallel can run side by side here.
#
# I/N is the part of the package to run, as in split-tests.sh (1/1 is all of
# it); each process takes an equal share of that part. PACKAGE is an import
# path or a ./path of the root module. The test binary is built once. A process
# that passes prints one line; one that fails prints its whole output. Set
# TEST_TIMEOUT for -test.timeout (default 3600s).
#
# TEST_RUN, a -run pattern, keeps only the tests whose name it matches.
# TEST_PROC_ENV, a directory of files 0, 1, 2 ..., gives each process the
# variables of one (with-pg-servers.sh); more processes than files share them. TEST_PROC_WRAP, a command, runs each process.
set -euo pipefail

usage="usage: test-procs.sh PROCS PACKAGE I/N [build flags...]"
procs="${1:?$usage}"
pkg="${2:?$usage}"
part="${3:?$usage}"
shift 3
if ! [[ "$procs" =~ ^[1-9][0-9]*$ && "$part" =~ ^[1-9][0-9]*/[1-9][0-9]*$ ]]; then
  echo "$usage" >&2
  exit 2
fi
i="${part%/*}"
n="${part#*/}"

here="$(cd "$(dirname "$0")" && pwd)"
tmp=$(mktemp -d)
pids=()
cleanup() {
  for pid in ${pids[@]+"${pids[@]}"}; do kill "$pid" 2>/dev/null || true; done
  rm -rf "$tmp"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

dir=$(go list -f '{{.Dir}}' "$pkg")
go test -c "$@" -o "$tmp/pkg.test" "$pkg"
if [ ! -x "$tmp/pkg.test" ]; then
  echo "$pkg has no tests"
  exit 0
fi
echo "built $pkg in ${SECONDS}s"
cd "$dir" # where go test runs a package's tests
"$tmp/pkg.test" -test.list "${TEST_RUN:-.*}" >"$tmp/names"

# Part I/N dealt round-robin among PROCS processes is parts I, I+N, I+2N ... of
# N*PROCS, so the processes together run exactly part I/N.
for ((p = 0; p < procs; p++)); do
  run=$("$here/split-tests.sh" -names "$tmp/names" "$((i + p * n))/$((n * procs))")
  mkdir "$tmp/tmp$p"
  (
    if [ -n "${TEST_PROC_ENV:-}" ]; then
      set -a
      files=("$TEST_PROC_ENV"/*)
      # shellcheck disable=SC1090 # written by with-pg-servers.sh
      . "$TEST_PROC_ENV/$((p % ${#files[@]}))"
      set +a
    fi
    export TMPDIR="$tmp/tmp$p"
    exec ${TEST_PROC_WRAP:+"$TEST_PROC_WRAP"} "$tmp/pkg.test" -test.paniconexit0 \
      -test.timeout "${TEST_TIMEOUT:-3600s}" -test.run "$run"
  ) </dev/null >"$tmp/out$p" 2>&1 &
  pids+=($!)
done

status=0
for ((p = 0; p < procs; p++)); do
  if wait "${pids[p]}"; then
    echo "ok    $pkg (part $part, process $((p + 1)) of $procs, done at ${SECONDS}s)"
  else
    status=1
    cat "$tmp/out$p"
    echo "FAIL  $pkg (part $part, process $((p + 1)) of $procs)"
  fi
done
pids=()
exit "$status"
