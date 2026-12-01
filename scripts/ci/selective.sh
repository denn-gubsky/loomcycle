# Sourced by changes.sh and select-packages.sh: decides whether CI runs only
# what the change can reach (diffing HEAD^1..HEAD) or everything.
#
# Selective:
# - a pull request: HEAD is GitHub's merge commit, HEAD^1 the base branch.
# - a push to main that adds exactly one commit: main only moves by squash
#   merge, so HEAD^1..HEAD is the merged pull request as it landed. Running
#   the whole suite again there doubled CI's load for every merge; the
#   nightly schedule still runs everything on main.
# Everything: the schedule, a manual dispatch, and a push that is not a
# single commit on top of the previous tip (CI_PUSH_BEFORE, the push event's
# `before`, is not HEAD^1): then HEAD^1..HEAD would miss part of the change.
#
# The checkout must fetch two commits (fetch-depth: 2).
ci_selective() {
  case "${GITHUB_EVENT_NAME:-}" in
    pull_request) return 0 ;;
    push)
      local parent
      parent=$(git rev-parse --verify --quiet HEAD^1) || return 1
      [ -n "${CI_PUSH_BEFORE:-}" ] && [ "$CI_PUSH_BEFORE" = "$parent" ]
      ;;
    *) return 1 ;;
  esac
}
