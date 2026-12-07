// What the installed @loomcycle/client can do.
//
// The core feature-tests the client it is handed (hasFiles), so a bridge
// built against an old client starts fine and refuses every file at the
// first one sent. The bridge image is built from its lock file, which once
// held a client older than putInboxFile while package.json allowed a newer
// one. installedClient names the client actually installed, so the bridge
// can say at boot what it runs with, and a test can fail when the lock file
// falls behind.

import { LoomcycleClient } from "@loomcycle/client";
import { readFileSync } from "node:fs";
import { createRequire } from "node:module";
import path from "node:path";

/** The client release that ships putInboxFile and the run input blocks. */
export const MIN_FILES_CLIENT = "1.168.0";

export interface InstalledClient {
  /** The installed @loomcycle/client version; undefined when it cannot be read. */
  version?: string;
  /** Whether the client has putInboxFile, which files need. */
  files: boolean;
}

export function installedClient(): InstalledClient {
  const files = typeof (LoomcycleClient.prototype as unknown as Record<string, unknown>).putInboxFile === "function";
  return { version: clientVersion(), files };
}

// The client's exports map does not expose its package.json, so find the
// file from the entry point the resolver picks.
function clientVersion(): string | undefined {
  try {
    let dir = path.dirname(createRequire(import.meta.url).resolve("@loomcycle/client"));
    for (let i = 0; i < 5; i++) {
      try {
        const p = JSON.parse(readFileSync(path.join(dir, "package.json"), "utf8")) as { name?: string; version?: string };
        if (p.name === "@loomcycle/client") return p.version;
      } catch {
        // no package.json here (dist/cjs has one without a name); go up
      }
      dir = path.dirname(dir);
    }
  } catch {
    // not resolvable through require; the version stays unknown
  }
  return undefined;
}

/** atLeast compares two x.y.z versions. */
export function atLeast(version: string, min: string): boolean {
  const a = version.split(/[.+-]/).slice(0, 3).map(Number);
  const b = min.split(".").map(Number);
  for (let i = 0; i < 3; i++) {
    if ((a[i] ?? 0) !== (b[i] ?? 0)) return (a[i] ?? 0) > (b[i] ?? 0);
  }
  return true;
}
