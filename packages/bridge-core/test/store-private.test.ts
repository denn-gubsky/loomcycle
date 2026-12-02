// The store holds conversation records (who talked to which agent, run ids,
// pending questions): its directory is private to the bridge's user.

import { mkdtemp, rm, stat } from "node:fs/promises";
import os from "node:os";
import path from "node:path";

import { afterEach, beforeEach, describe, expect, it } from "vitest";

import { writePrivate } from "../src/store.js";

let dir: string;
let oldUmask: number;
beforeEach(async () => {
  dir = await mkdtemp(path.join(os.tmpdir(), "bridge-store-"));
  oldUmask = process.umask(0); // an open umask would make 0755 the mkdir default
});
afterEach(async () => {
  process.umask(oldUmask);
  await rm(dir, { recursive: true, force: true });
});

describe("writePrivate", () => {
  it("creates the store's directory 0700 and the file 0600", async () => {
    const file = path.join(dir, "state", "nested", "store.json");
    await writePrivate(file, "{}");
    expect((await stat(path.dirname(file))).mode & 0o777).toBe(0o700);
    expect((await stat(file)).mode & 0o777).toBe(0o600);
  });
});
