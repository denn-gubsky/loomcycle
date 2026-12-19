// Builds the copy of @loomcycle/client the workspace session image vendors
// at /opt/loomcycle/node/@loomcycle/client (RFC IO §8): one CommonJS file
// and its package.json, in workspace-bundle/ (git-ignored, and outside
// dist/ so an npm publish never carries it).
//
// CommonJS because the image puts it on NODE_PATH, which require() reads
// and an ES module import does not. The client depends on nothing, so the
// bundle is the client's own code only.
import { build } from "esbuild";
import { mkdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const root = resolve(dirname(fileURLToPath(import.meta.url)), "..");
const out = resolve(root, "workspace-bundle");
const pkg = JSON.parse(readFileSync(resolve(root, "package.json"), "utf8"));

rmSync(out, { recursive: true, force: true });
mkdirSync(out);
await build({
  entryPoints: [resolve(root, "src/index.ts")],
  bundle: true,
  platform: "node",
  format: "cjs",
  target: "node18",
  outfile: resolve(out, "index.js"),
  logLevel: "warning",
});
writeFileSync(
  resolve(out, "package.json"),
  JSON.stringify(
    { name: pkg.name, version: pkg.version, license: pkg.license, main: "index.js", type: "commonjs" },
    null,
    2,
  ) + "\n",
);
