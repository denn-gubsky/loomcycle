#!/usr/bin/env bash
# Compares .github/rulesets/<name>.json with the live ruleset of that name and
# exits 1 on any difference; `--export` prints the live ruleset in the file's
# shape instead (redirect it over the file, keep the `_note` key).
#
#   scripts/ci/ruleset-check.sh [--export] [<name>]    (default: main-protect)
#
# A ruleset whose file is not in the repository yet is skipped with a note:
# tags-protect (only admins create, move or delete tags) is made by the owner
# in the GitHub settings first, then exported here.
#
# Both sides are reduced to the fields that decide behaviour (ids, timestamps
# and links dropped) and sorted, so only a real change shows as drift.
# Needs `gh` and `jq`; GH_TOKEN for the API (reading a public repo's ruleset
# needs no special permission).
set -euo pipefail

repo="${GITHUB_REPOSITORY:-denn-gubsky/loomcycle}"
export_only=""
if [ "${1:-}" = "--export" ]; then
  export_only=1
  shift
fi
name="${1:-main-protect}"
case "$name" in
*[!a-z0-9-]* | "")
  echo "ruleset name '$name' must be lowercase letters, digits and -" >&2
  exit 2
  ;;
esac
file="$(dirname "$0")/../../.github/rulesets/$name.json"
if [ -z "$export_only" ] && [ ! -f "$file" ]; then
  echo "skip: .github/rulesets/$name.json is not in the repository yet. Create the ruleset in Settings -> Rules -> Rulesets, then export it: scripts/ci/ruleset-check.sh --export $name > .github/rulesets/$name.json"
  exit 0
fi

norm='
  {name, target, enforcement, conditions, bypass_actors,
   rules: (.rules | map(
     if .type == "required_status_checks"
     then .parameters.required_status_checks |= sort_by(.context)
     else . end) | sort_by(.type))}'

id=$(gh api "repos/$repo/rulesets" --jq ".[] | select(.name == \"$name\") | .id")
if [ -z "$id" ]; then
  echo "ruleset $name not found in $repo" >&2
  exit 1
fi
live=$(gh api "repos/$repo/rulesets/$id" | jq -S "$norm")

if [ -n "$export_only" ]; then
  echo "$live"
  exit 0
fi

want=$(jq -S "$norm" "$file")

# The API hides bypass_actors (returns null) from a token that cannot
# administer the ruleset, and the workflow's GITHUB_TOKEN cannot. Comparing
# null against the file would report drift on every run, so that field is
# left out then, and the log says it went unchecked; an admin token (`gh`
# signed in as the owner) checks it.
if [ "$(jq '.bypass_actors == null' <<<"$live")" = "true" ]; then
  echo "note: this token cannot read bypass_actors; they are not compared (run with an admin token to check them)" >&2
  live=$(jq -S 'del(.bypass_actors)' <<<"$live")
  want=$(jq -S 'del(.bypass_actors)' <<<"$want")
fi
if [ "$live" != "$want" ]; then
  echo "ruleset drift: live $name differs from .github/rulesets/$name.json" >&2
  diff <(echo "$want") <(echo "$live") >&2 || true
  exit 1
fi
echo "ruleset $name matches .github/rulesets/$name.json"
