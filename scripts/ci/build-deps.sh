#!/usr/bin/env bash
# Downloads every in-tree module's dependencies and compiles them, and the
# standard library, into the Go build cache: once plain, once with the go-race
# job's flags. The go-deps job in ci.yml saves the result for the other jobs.
#
# It compiles none of our packages and runs no test. `go test` keeps its
# results in the same cache, and a cache that held any would let the nightly
# run report a test as passed without running it.
set -euo pipefail
cd "$(dirname "$0")/../.."

race=(-race '-gcflags=modernc.org/...=-race=false' '-gcflags=gopkg.in/yaml.v3=-race=false')

while read -r dir; do
  echo "==> $dir" >&2
  (
    cd "$dir"
    go mod download
    for mode in plain race; do
      flags=()
      [ "$mode" = plain ] || flags=("${race[@]}")
      # What our packages and their tests import from other modules.
      deps=$(go list ${flags[@]+"${flags[@]}"} -deps -test \
        -f '{{if not (or .Standard .ForTest)}}{{.ImportPath}}{{end}}' ./... |
        { grep -vE '^github\.com/denn-gubsky/loomcycle(/|\.test$|$)' || true; } | sort -u)
      # shellcheck disable=SC2086 # a list of import paths
      go build ${flags[@]+"${flags[@]}"} std $deps
    done
  )
done < <(scripts/ci/modules.sh)
