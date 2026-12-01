#!/usr/bin/env bash
# Prints, as JSON for the go-race job's strategy.matrix, how the race suite is
# split across jobs. ci.yml's changes job runs it (on the same kind of runner
# the race jobs will get) and hands the result over as an output.
#
#   race-matrix.sh [github-hosted|self-hosted]     (default: $RUNNER_ENVIRONMENT)
#
# github-hosted: 7 shards. A hosted runner has 4 cores, and internal/api/http
# and internal/tools/builtin are each ~2,100 tests that run one after another,
# so each is split by test name across runners (split: I/N, dealt by
# scripts/ci/split-tests.sh). Sized from the first sharded run: api/http
# halves 381s, builtin halves 291s, the rest 553s.
#
# self-hosted: 3 shards. Every self-hosted slot shares one 12-vCPU VM, so a
# split shard buys no cores, only another checkout, toolchain setup and test
# binary build of the same package. The two big packages share a shard and run
# side by side (go test runs packages in parallel); the rest keep theirs.
#
# In both layouts the last shard ("rest") runs ./... without every package the
# others name, so each package runs exactly once;
# TestRaceMatrix_EveryPackageRunsOnce holds both layouts to that.
set -euo pipefail

big='./internal/api/http/ ./internal/tools/builtin/'
cmdstore='./cmd/... ./internal/store/... ./internal/snapshot/...'
rest_without="$big $cmdstore"

case "${1:-${RUNNER_ENVIRONMENT:-github-hosted}}" in
self-hosted)
  jq -nc --arg big "$big" --arg cs "$cmdstore" --arg rw "$rest_without" '{include: [
    {shard: "api/http, tools/builtin", within: $big},
    {shard: "cmd, store, snapshot", within: $cs},
    {shard: "rest", within: "./...", without: $rw}
  ]}'
  ;;
github-hosted)
  jq -nc --arg cs "$cmdstore" --arg rw "$rest_without" '{include: [
    {shard: "api/http 1/3", within: "./internal/api/http/", split: "1/3"},
    {shard: "api/http 2/3", within: "./internal/api/http/", split: "2/3"},
    {shard: "api/http 3/3", within: "./internal/api/http/", split: "3/3"},
    {shard: "tools/builtin 1/2", within: "./internal/tools/builtin/", split: "1/2"},
    {shard: "tools/builtin 2/2", within: "./internal/tools/builtin/", split: "2/2"},
    {shard: "cmd, store, snapshot", within: $cs},
    {shard: "rest", within: "./...", without: $rw}
  ]}'
  ;;
*)
  echo "race-matrix.sh: unknown runner environment '${1:-}'" >&2
  exit 2
  ;;
esac
