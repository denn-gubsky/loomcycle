#!/usr/bin/env bash
# Fails when the repository has open code-scanning alerts: each one is either
# fixed or dismissed with a one-sentence reason (docs/SECURITY-TRIAGE.md), so
# the open count is zero. Needs `gh`, GH_TOKEN with security-events: read.
#
# Prints only the count and a link. The repository is public and so are its
# workflow logs (and step summaries): a list of open alerts with rule ids and
# file locations would tell anyone where unfixed findings are.
set -euo pipefail

repo="${GITHUB_REPOSITORY:-denn-gubsky/loomcycle}"
n=$(gh api --paginate "repos/$repo/code-scanning/alerts?state=open&per_page=100" --jq 'length' | paste -sd+ - | bc)
if [ "${n:-0}" -gt 0 ]; then
  echo "$n open code-scanning alert(s); triage them (fix, or dismiss with a reason):" >&2
  echo "https://github.com/$repo/security/code-scanning" >&2
  exit 1
fi
echo "no open code-scanning alerts"
