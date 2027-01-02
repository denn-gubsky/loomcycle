#!/usr/bin/env bash
# previous-release.sh OUT — builds the newest released version's binary at OUT.
# From the tag's source, not the release's archive: the archives are uploaded
# some time after the tag.
set -euo pipefail
out=${1:?usage: previous-release.sh OUT}
remote=${PREVIOUS_RELEASE_REMOTE:-origin}
tag=$(git ls-remote --tags --refs "$remote" 'v*' | sed 's|.*refs/tags/||' | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | sort -V | tail -1)
[ -n "$tag" ] || { echo "previous-release.sh: $remote has no vX.Y.Z tag" >&2; exit 1; }
git fetch -q --depth 1 --no-tags "$remote" "refs/tags/$tag"
src=$(mktemp -d)
trap 'rm -rf "$src"' EXIT
git archive FETCH_HEAD | tar -x -C "$src"
echo "previous-release.sh: building $tag" >&2
(cd "$src" && go build -o "$src/loomcycle.out" ./cmd/loomcycle)
mv "$src/loomcycle.out" "$out"
