import { existsSync, readFileSync } from "node:fs";
import { createRequire } from "node:module";
import path from "node:path";
import { pathToFileURL } from "node:url";
import { describe, expect, it } from "vitest";

// The image is built from this package's lock file, and bridge-core uses
// whichever @loomcycle/client that lock installs. The other tests hand the
// core a fake client with putInboxFile, so they pass on any client: an image
// once shipped a client older than putInboxFile and refused every file. These
// read the client bridge-core really loads here.

const MIN = [1, 168, 0];

// Resolve the client from bridge-core's own directory: a copy nested under
// bridge-core would win over the hoisted one. bridge-core exports only an
// ESM entry, so find its directory on the lookup paths instead.
function coreClientEntry(): string {
  const req = createRequire(import.meta.url);
  for (const dir of req.resolve.paths("@loomcycle/bridge-core") ?? []) {
    const pkg = path.join(dir, "@loomcycle", "bridge-core", "package.json");
    if (existsSync(pkg)) return createRequire(pkg).resolve("@loomcycle/client");
  }
  throw new Error("@loomcycle/bridge-core is not installed");
}

function clientVersion(entry: string): string {
  let dir = path.dirname(entry);
  for (let i = 0; i < 5; i++) {
    try {
      const p = JSON.parse(readFileSync(path.join(dir, "package.json"), "utf8")) as { name?: string; version?: string };
      if (p.name === "@loomcycle/client" && p.version) return p.version;
    } catch {
      // keep going up
    }
    dir = path.dirname(dir);
  }
  throw new Error(`no @loomcycle/client package.json above ${entry}`);
}

describe("the @loomcycle/client bridge-core loads", () => {
  it("is 1.168.0 or later", () => {
    const v = clientVersion(coreClientEntry()).split(".").map(Number);
    const newer = v[0] !== MIN[0] ? v[0] > MIN[0] : v[1] !== MIN[1] ? v[1] > MIN[1] : v[2] >= MIN[2];
    expect(newer, `installed @loomcycle/client ${v.join(".")}`).toBe(true);
  });

  it("has putInboxFile, which files need", async () => {
    const mod = (await import(pathToFileURL(coreClientEntry()).href)) as {
      LoomcycleClient: { prototype: Record<string, unknown> };
    };
    expect(typeof mod.LoomcycleClient.prototype.putInboxFile).toBe("function");
  });
});
