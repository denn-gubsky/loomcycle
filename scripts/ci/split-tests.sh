#!/usr/bin/env bash
# Prints a -run regexp that selects part I of N of PACKAGE's top-level tests,
# for splitting one package's tests across CI runners.
#
#   split-tests.sh PACKAGE I/N [go test build flags...]
#   split-tests.sh -names FILE I/N     # the names are already in FILE, one a line
#
# The names come from `go test -list`, built with the same flags as the run so
# the run reuses the build. They are sorted and dealt round-robin, so every
# test lands in exactly one part: the parts together are the whole package,
# and a test added later joins a part with no list to update. Examples and
# fuzz seed corpora run as tests too, so they are dealt out the same way.
#
# PACKAGE is an import path (what select-packages.sh prints), listed from the
# directory of the in-tree module that owns it (scripts/ci/in-modules.sh), or a
# relative path, listed from the current directory.
set -euo pipefail

names_file=
if [ "${1:-}" = -names ]; then
  names_file="${2:?usage: split-tests.sh -names FILE I/N}"
  shift
fi
pkg="${1:?usage: split-tests.sh PACKAGE I/N [build flags...]}"
part="${2:?usage: split-tests.sh PACKAGE I/N [build flags...]}"
shift 2
i="${part%/*}"
n="${part#*/}"
if ! [[ "$i" =~ ^[0-9]+$ && "$n" =~ ^[0-9]+$ ]] || [ "$i" -lt 1 ] || [ "$i" -gt "$n" ]; then
  echo "split-tests.sh: part must be I/N with 1 <= I <= N, got $part" >&2
  exit 2
fi

if [ -n "$names_file" ]; then
  list=(cat "$names_file")
elif [[ "$pkg" == .* ]]; then
  list=(go test "$@" -list '.*' "$pkg")
else
  list=("$(dirname "$0")/in-modules.sh" go test "$@" -list '.*' -- "$pkg")
fi
names=$("${list[@]}" | grep -E '^(Test|Example|Fuzz)[A-Za-z0-9_]*$' | sort)
if [ -z "$names" ]; then
  echo "split-tests.sh: $pkg lists no tests" >&2
  exit 1
fi
# "Test" is written once, not per name: the pattern is one argument, and Linux
# takes no argument over 128 KiB (half of internal/tools/builtin reached it).
mine=$(awk -v i="$i" -v n="$n" '
  (NR - 1) % n != i - 1 { next }
  sub(/^Test/, "")      { tests = tests sep $0; sep = "|"; found = 1; next }
                        { other = other "|" $0 }
  END                   { print (found ? "Test(" tests ")" other : substr(other, 2)) }' <<<"$names")
if [ -z "$mine" ]; then
  # More parts than tests: this part has nothing. A pattern that matches no
  # name runs nothing, which is what this part should do.
  echo '^$'
  exit 0
fi
echo "^($mine)\$"
