import { describe, expect, it } from "vitest";
import { atLeast, installedClient, MIN_FILES_CLIENT } from "../src/client.js";

// The other tests hand the core a fake client that has putInboxFile, so they
// pass whatever client the lock file installs. These read the installed one:
// a lock file that falls behind the release files need fails here, not in a
// person's chat.

describe("the installed @loomcycle/client", () => {
  it("has putInboxFile, which files need", () => {
    expect(installedClient().files).toBe(true);
  });

  it(`is ${MIN_FILES_CLIENT} or later`, () => {
    const { version } = installedClient();
    expect(version).toBeDefined();
    expect(atLeast(version!, MIN_FILES_CLIENT)).toBe(true);
  });
});

describe("atLeast", () => {
  it("compares x.y.z numerically", () => {
    expect(atLeast("1.180.0", "1.168.0")).toBe(true);
    expect(atLeast("1.168.0", "1.168.0")).toBe(true);
    expect(atLeast("1.141.0", "1.168.0")).toBe(false);
    expect(atLeast("1.99.0", "1.168.0")).toBe(false);
    expect(atLeast("2.0.0", "1.168.0")).toBe(true);
  });
});
