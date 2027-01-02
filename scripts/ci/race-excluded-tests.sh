#!/usr/bin/env bash
# Runs, without -race, the tests that the named packages keep out of it.
#
#   race-excluded-tests.sh PACKAGE...    (import paths, as select-packages.sh prints)
#
# A test that is one goroutine working through a large input costs five to
# fifteen times as much under the race detector and can find no race there, so
# it is in a file with "//go:build !race". A -race run does not compile such a
# file, and no other job is sure to run it: this does.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
cd "$here/../.."
module=github.com/denn-gubsky/loomcycle

names=()
pkgs=()
while read -r file; do
  pkg="$module/$(dirname "$file")"
  case " $* " in *" $pkg "*) ;; *) continue ;; esac
  tests=$(sed -nE 's/^func (Test[A-Za-z0-9_]*)\(.*/\1/p' "$file")
  [ -n "$tests" ] || continue # a file of helpers
  # shellcheck disable=SC2206 # one name a line
  names+=($tests)
  pkgs+=("$pkg")
done < <(git grep -l '^//go:build !race$' -- '*_test.go')

if [ ${#names[@]} -eq 0 ]; then
  echo "these packages keep no test out of the race detector"
  exit 0
fi
# shellcheck disable=SC2207 # import paths hold no spaces
pkgs=($(printf '%s\n' "${pkgs[@]}" | sort -u))
run="^($(IFS='|' && echo "${names[*]}"))\$"
"$here/in-modules.sh" go test -count=1 -timeout 3600s -run "$run" -- "${pkgs[@]}"
