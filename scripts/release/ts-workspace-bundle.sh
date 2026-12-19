#!/usr/bin/env bash
# Builds adapters/ts/workspace-bundle/: the copy of @loomcycle/client that
# Dockerfile.workspace vendors at /opt/loomcycle/node (RFC IO §8), so a
# workspace program's require('@loomcycle/client') works with no npm access.
# .goreleaser.yaml runs this as a before hook and CI runs it before it builds
# the session image: goreleaser's image context holds only listed files, and
# the bundle is built, not committed.
#
# Run from anywhere; needs Node and npm (it installs the adapter's pinned
# devDependencies, esbuild among them).
set -euo pipefail
cd "$(dirname "$0")/../../adapters/ts"
npm ci --no-audit --no-fund
npm run bundle:workspace
