#!/usr/bin/env bash
# Fails when any version of any repository ruleset saved in the last
# LOOKBACK_DAYS (default 8: the weekly governance run plus a day) had a bypass
# list other than an empty one or the one its .github/rulesets/<name>.json
# declares. main-protect declares none; tags-protect declares the admin bypass
# that lets the owner push a release tag.
#
# The drift check (ruleset-check.sh) compares only the ruleset as it is now, so
# a bypass switched on for half a minute to merge a pull request, and off
# again, never showed: that happened twice on 2026-12-01 and 2026-12-02, once
# merging a pull request with a required check failing. The ruleset history
# keeps every version, and this reads it.
#
# GH_TOKEN must be able to read bypass_actors: a fine-grained token with
# "Administration: read" on this repository (the RULESET_READ_TOKEN secret).
# A version whose bypass list the token cannot read fails the check, so a
# token without that permission cannot pass it by seeing nothing.
#
# If a bypass was ever needed, record it (docs/SECURITY-TRIAGE.md: the pull
# request and the reason); this check still fails once for it, which is the
# point: someone reads the record.
#
# Needs `gh` and `jq`.
set -euo pipefail

repo="${GITHUB_REPOSITORY:-denn-gubsky/loomcycle}"
rulesets="$(dirname "$0")/../../.github/rulesets"
days="${LOOKBACK_DAYS:-8}"
case "$days" in
'' | *[!0-9]*)
  echo "LOOKBACK_DAYS '$days' is not a whole number of days" >&2
  exit 2
  ;;
esac
since=$(($(date +%s) - days * 86400))

# GitHub writes updated_at with a fraction and an offset
# (2026-12-02T14:44:36.391+02:00); jq's fromdateiso8601 takes neither.
epoch='def epoch:
  capture("^(?<d>[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2})(\\.[0-9]+)?(?<z>Z|[+-][0-9]{2}:[0-9]{2})$") as $c
  | ($c.d + "Z" | fromdateiso8601)
    - (if $c.z == "Z" then 0
       else (($c.z[1:3] | tonumber) * 3600 + ($c.z[4:6] | tonumber) * 60)
            * (if $c.z[0:1] == "+" then 1 else -1 end) end);'

failed=0
checked=0
for id in $(gh api "repos/$repo/rulesets?includes_parents=false" --jq '.[].id'); do
  name=$(gh api "repos/$repo/rulesets/$id" --jq .name)
  # A ruleset with no file here declares no bypass.
  declared="[]"
  if [ -f "$rulesets/$name.json" ]; then
    declared=$(jq -cS '.bypass_actors // [] | sort' "$rulesets/$name.json")
  fi
  versions=$(gh api --paginate "repos/$repo/rulesets/$id/history?per_page=100" |
    jq -r --argjson since "$since" "$epoch"' .[] | select((.updated_at | epoch) >= $since) | .version_id')
  for v in $versions; do
    checked=$((checked + 1))
    state=$(gh api "repos/$repo/rulesets/$id/history/$v")
    bypass=$(jq -cS '.state.bypass_actors | if . == null then null else sort end' <<<"$state")
    at=$(jq -r '.updated_at' <<<"$state")
    if [ "$bypass" = "null" ]; then
      echo "::error::ruleset $name version $v ($at): this token cannot read bypass_actors; give RULESET_READ_TOKEN Administration: read" >&2
      failed=1
    elif [ "$bypass" != "[]" ] && [ "$bypass" != "$declared" ]; then
      echo "::error::ruleset $name version $v ($at) allowed a bypass: $bypass. Record why in docs/SECURITY-TRIAGE.md; do not leave it on." >&2
      failed=1
    fi
  done
done
echo "read $checked ruleset version(s) saved in the last $days day(s)"
exit "$failed"
