#!/usr/bin/env bash
# Prints, as key=true|false lines for $GITHUB_OUTPUT, which parts of the tree
# a pull request changes, so a CI job whose part is untouched is skipped.
#
# A pull request, and a push that lands one squash-merged commit on main, are
# classified by their diff; anything else (the nightly schedule, a manual
# dispatch, a push of several commits) sets every key (scripts/ci/selective.sh).
# A change to the workflow or to these scripts also sets every key, so a
# change to how CI decides is proven on everything.
#
# go is decided by scripts/ci/affected, not by file extension: Go tests read
# the TS adapter, the proto, web/ and the bundles, so a change there concerns
# Go too. The census tests that walk the whole repository are left out of
# that decision (-no-walkers); when go is true they run with everything else.
#
# CI_DIFF_BASE and CI_DIFF_HEAD replay another change locally, e.g.
#   GITHUB_EVENT_NAME=pull_request CI_DIFF_BASE=abc^ CI_DIFF_HEAD=abc scripts/ci/changes.sh
set -euo pipefail

base="${CI_DIFF_BASE:-HEAD^1}"
head="${CI_DIFF_HEAD:-HEAD}"

keys=(go runtime kb workspace render web hosts ts python bridges landing proto)

all() {
  for k in "${keys[@]}"; do echo "$k=true"; done
}

# shellcheck source=scripts/ci/selective.sh
. "$(dirname "$0")/selective.sh"
if ! ci_selective; then
  all
  exit 0
fi

changed=$(git diff --name-only --no-renames "$base" "$head")
echo "changed files:" >&2
sed 's/^/  /' <<<"$changed" >&2

if grep -qE '^(\.github/workflows/ci\.yml|scripts/ci/)' <<<"$changed"; then
  all
  exit 0
fi

has() { grep -qE "$1" <<<"$changed" && echo true || echo false; }

go=false
# scripts/release/ holds the license-bundle script the go job runs. The
# worker and workspace images are built and smoke-tested in a go job
# (render-office), and no Go package reads their Dockerfiles.
if grep -qE '^(go\.mod|go\.sum|Makefile|scripts/release/.*|Dockerfile\.(worker|workspace))$' <<<"$changed"; then
  go=true
else
  bin="${RUNNER_TEMP:-${TMPDIR:-/tmp}}/loomcycle-affected"
  [ -x "$bin" ] || go build -o "$bin" ./scripts/ci/affected
  if [ -n "$("$bin" -base "$base" -head "$head" -no-walkers -explain)" ]; then
    go=true
  fi
fi

runtime=$go
if [ "$(has '^test/runtime/')" = true ]; then runtime=true; fi

echo "go=$go"
echo "runtime=$runtime"
# The heavy suites a pull request runs only when it changes their own area;
# reached through an import alone, they wait for the nightly run, which sets
# every key. kb: the SQL Memory / knowledge-base Postgres tier (the documents,
# ontology and statements tests in internal/tools/builtin). workspace: the
# container engine job. render: the LibreOffice, epubcheck and PDF job.
deps='^(go\.mod|go\.sum)$'
kb=false
if [ "$go" = true ] && grep -qE "$deps|^internal/(sqlmem|memory|projection|search|recall)/|^internal/tools/builtin/(document|memory|path|dirent|recall)[^/]*$" <<<"$changed"; then kb=true; fi
echo "kb=$kb"
echo "workspace=$(has "$deps|^internal/(workspace|wsspec|workspacelink|workerlink|toolchainname|procgroup|netguard)/|^test/runtime/workspace/|^Dockerfile\.workspace$")"
echo "render=$(has "$deps|^internal/(files|convert|conversion)/|^internal/tools/builtin/(file|render)[^/]*$|^Dockerfile\.(worker|workspace)$|^adapters/ts/(src/|scripts/|package(-lock)?\.json$|tsconfig[^/]*\.json$)|^scripts/release/ts-workspace-bundle\.sh$|^adapters/python/loomcycle/(__init__|errors|events|signature|surface_tree|workspace)\.py$")"
echo "web=$(has '^(web|packages/(i18n|library|explorer|memory-view|def-fields|universe|code-editor|fluid-host))/')"
# The published React packages, as a Next.js host app builds them.
echo "hosts=$(has '^packages/(library|explorer|memory-view|def-fields|universe|code-editor|loomboard|fluid-host)/')"
echo "ts=$(has '^adapters/ts/')"
echo "python=$(has '^adapters/python/')"
echo "bridges=$(has '^(packages/bridge-[^/]+|deploy/bridges)/')"
# The landing server's tests also read the static site it serves.
echo "landing=$(has '^(cloud-deployment/landing|cloud-web)/')"
echo "proto=$(has '^(proto|internal/api/grpc/loomcyclepb|adapters/python/loomcycle/_generated)/|^(go\.mod|Makefile)$')"
