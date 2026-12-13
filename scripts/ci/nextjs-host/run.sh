#!/usr/bin/env bash
# Build every published React package from source, pack it, install the
# tarballs into a minimal Next.js app and run `next build`.
#
# The packages are built and tested by Vite, which tolerates things other
# bundlers refuse. Explorer 0.20.0 and def-fields 0.4.0 shipped a stylesheet
# whose comment held a "*/", and @loomboard/chat a Vite-only `?url` import:
# both failed a Next.js host's build (Turbopack) and nothing here noticed.
#
# Usage: scripts/ci/nextjs-host/run.sh [workdir]   (default: a temp dir)
set -euo pipefail

root=$(git rev-parse --show-toplevel)
work=${1:-$(mktemp -d)}
here="$root/scripts/ci/nextjs-host"
# code-editor first: explorer depends on it.
pkgs="code-editor def-fields explorer fluid-host library loomboard memory-view universe"

mkdir -p "$work/tgz"
for p in $pkgs; do
  echo "::group::build @loomcycle/$p"
  (cd "$root/packages/$p" && { [ -d node_modules ] || npm ci --no-audit --no-fund; } \
    && npm run build:lib && npm pack --ignore-scripts --pack-destination "$work/tgz")
  echo "::endgroup::"
done

rm -rf "$work/app"
cp -R "$here/fixture" "$work/app"
# Every @loomcycle package resolves to its tarball, the dependencies between
# them too (explorer → code-editor, the peers of library and universe).
WORK="$work" PKGS="$pkgs" node -e '
  const fs = require("fs");
  const { WORK, PKGS } = process.env;
  const local = {};
  for (const p of PKGS.split(" ")) {
    const t = fs.readdirSync(WORK + "/tgz").find((f) => f.startsWith("loomcycle-" + p + "-"));
    local["@loomcycle/" + p] = "file:" + WORK + "/tgz/" + t;
  }
  const pkg = {
    name: "nextjs-host-fixture", private: true,
    dependencies: {
      next: "16.2.11", react: "19.2.4", "react-dom": "19.2.4",
      "@loomcycle/client": "1.174.0", mermaid: "12.4.0", three: "0.187.0",
      ...local,
    },
    overrides: local,
  };
  fs.writeFileSync(WORK + "/app/package.json", JSON.stringify(pkg, null, 2));
'

cd "$work/app"
echo "::group::npm install"
npm install --no-audit --no-fund
echo "::endgroup::"
NEXT_TELEMETRY_DISABLED=1 npx next build
