#!/usr/bin/env bash
# Prints, space-separated, the packages a CI test step runs: those the
# space-separated go list patterns WITHIN name, less those EXCLUDE names.
#
# On a pull request, and on a push that lands one squash-merged commit on
# main: only the packages whose tests can see the change (scripts/ci/affected),
# measured from HEAD^1 (scripts/ci/selective.sh says when). That needs the
# checkout to fetch two commits (fetch-depth: 2). Anywhere else (the nightly
# schedule, a manual dispatch): every package the patterns name, so main still
# runs the full suite every night and a test the selection cannot see still
# fails there.
#
# Both cases cover every in-tree Go module (scripts/ci/modules.sh): the
# patterns are matched as go list matches them, but over the packages of all
# of them, so "./..." also names a nested module's packages, which go list
# from the root does not. Run the result with scripts/ci/in-modules.sh, which
# tests each package from its own module.
#
# CI_SELECT_DIRECT=1 narrows the pull-request case to the packages the change
# itself is in and the tests that read a changed path, leaving out their
# importers (affected -direct). The race shards run -race on that set and the
# rest of the selection without it. It has no effect where everything runs.
#
# Empty output means the step has nothing to run.
set -euo pipefail

within="${1:?usage: select-packages.sh WITHIN [EXCLUDE]}"
exclude="${2:-}"

# Built every time rather than reused if present: the build cache makes it a
# link, and a binary left from an older checkout would select by old rules.
bin="${RUNNER_TEMP:-${TMPDIR:-/tmp}}/loomcycle-affected"
go build -o "$bin" ./scripts/ci/affected

# shellcheck source=scripts/ci/selective.sh
. "$(dirname "$0")/selective.sh"
if ! ci_selective; then
  "$bin" -all -within "$within" -exclude "$exclude" | tr '\n' ' '
  exit 0
fi

# -explain goes to stderr, so the job log says why each package runs.
direct=()
[ "${CI_SELECT_DIRECT:-}" = 1 ] && direct=(-direct)
"$bin" -base HEAD^1 -head HEAD -within "$within" -exclude "$exclude" ${direct[@]+"${direct[@]}"} -explain | tr '\n' ' '
