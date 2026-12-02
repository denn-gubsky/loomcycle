#!/usr/bin/env bash
# Compares .github/rulesets/main-protect.json with the live `main` ruleset and
# exits 1 on any difference; `--export` prints the live ruleset in the file's
# shape instead (redirect it over the file, keep the `_note` key).
#
# Both sides are reduced to the fields that decide behaviour (ids, timestamps
# and links dropped) and sorted, so only a real change shows as drift.
# Needs `gh` and `jq`; GH_TOKEN for the API (reading a public repo's ruleset
# needs no special permission).
set -euo pipefail

repo="${GITHUB_REPOSITORY:-denn-gubsky/loomcycle}"
file="$(dirname "$0")/../../.github/rulesets/main-protect.json"
name="main-protect"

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

if [ "${1:-}" = "--export" ]; then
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
  echo "ruleset drift: live $name differs from .github/rulesets/main-protect.json" >&2
  diff <(echo "$want") <(echo "$live") >&2 || true
  exit 1
fi
echo "ruleset $name matches .github/rulesets/main-protect.json"
