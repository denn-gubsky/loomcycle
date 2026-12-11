#!/usr/bin/env bash
# Fails unless the commit a release publishes is on main.
#
#   scripts/ci/tag-on-main.sh [<ref>]     (default: $GITHUB_SHA)
#
# A commit on main passed the main ruleset (review, required checks); a tag can
# be pushed on any commit. Every tag-triggered publishing workflow runs this
# before it builds, so a tag on a branch or a stray commit publishes nothing.
# It asks the GitHub API, so the job needs no git history: compare main with
# the commit, and the commit is on main when it is behind main or the same.
#
# This catches a mistake. It does not stop a write account on purpose: the
# workflow file at the tagged commit is the one that runs, and it could drop
# this step. The `release` environment's reviewer and the tag ruleset do that.
#
# Needs `gh`, GH_TOKEN (contents: read) and GITHUB_REPOSITORY.
set -euo pipefail

repo="${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is not set}"
ref="${1:-${GITHUB_SHA:?GITHUB_SHA is not set}}"

# A ref name reaches the API path, so keep it to what a git ref may hold.
if ! printf '%s' "$ref" | grep -Eq '^[A-Za-z0-9][A-Za-z0-9._/-]{0,199}$'; then
  echo "::error::ref '$ref' has characters a tag or commit name does not" >&2
  exit 1
fi

sha=$(gh api "repos/$repo/commits/$ref" --jq .sha)
if ! printf '%s' "$sha" | grep -Eq '^[0-9a-f]{40}$'; then
  echo "::error::could not resolve $ref to a commit" >&2
  exit 1
fi
status=$(gh api "repos/$repo/compare/main...$sha" --jq .status)
case "$status" in
identical | behind)
  echo "commit $sha ($ref) is on main"
  ;;
*)
  echo "::error::commit $sha ($ref) is not on main (compare status: $status). Tag a commit on main: a release publishes only reviewed code." >&2
  exit 1
  ;;
esac
