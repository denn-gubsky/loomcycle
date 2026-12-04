import { describe, expect, it } from "vitest";
import { captureFindings, displayName, findingText, formatBytes, sectionCounts, shortTime } from "./model";

describe("sectionCounts", () => {
  it("counts every row array of a section, in envelope order", () => {
    const env = {
      sections: {
        users: { version: "1", entries: [{}, {}], bootstraps: [{}] },
        acl: { version: "1", lists: [{}], groups: [], members: [{}, {}], bindings: [{}] },
        agent_defs: { version: "1", entries: [] },
        sqlmem: null,
      },
    };
    expect(sectionCounts(env)).toEqual([
      { key: "users", count: 3 },
      { key: "acl", count: 4 },
      { key: "agent_defs", count: 0 },
    ]);
  });

  it("leaves the capture findings out of the contents", () => {
    const env = { sections: { capture_findings: { version: "1", entries: [{}] }, memory: { version: "1", entries: [{}] } } };
    expect(sectionCounts(env).map((s) => s.key)).toEqual(["memory"]);
  });

  it("has nothing to count before the envelope is read", () => {
    expect(sectionCounts(undefined)).toEqual([]);
  });
});

describe("captureFindings / findingText", () => {
  it("names where a finding is, never a value", () => {
    const env = {
      sections: {
        capture_findings: {
          version: "1",
          entries: [{ section: "mcp_server_defs", tenant_id: "acme", name: "github", field: "body.headers.Authorization", detector: "credential-header-name" }],
        },
      },
    };
    const [f] = captureFindings(env);
    expect(findingText(f!)).toBe("mcp_server_defs: tenant acme / github, field body.headers.Authorization (credential-header-name)");
    expect(captureFindings({ sections: {} })).toEqual([]);
  });
});

describe("displayName / shortTime / formatBytes", () => {
  it("names a snapshot by its description, else its id", () => {
    expect(displayName({ id: "snap_1", created_at: "", schema_version: 1, byte_size: 0, label: "nightly" })).toBe("nightly");
    expect(displayName({ id: "snap_1", created_at: "", schema_version: 1, byte_size: 0, label: "  " })).toBe("snap_1");
  });
  it("shows the time for today and the date otherwise", () => {
    const now = new Date(2026, 11, 4, 12, 0);
    expect(shortTime(new Date(2026, 11, 4, 7, 5).toISOString(), now)).toBe("07:05");
    expect(shortTime(new Date(2026, 10, 30, 7, 5).toISOString(), now)).toBe("2026-11-30");
    expect(shortTime("garbage", now)).toBe("garbage");
  });
  it("scales bytes up to TiB", () => {
    expect(formatBytes(512)).toBe("512 B");
    expect(formatBytes(1536)).toBe("1.5 KiB");
    expect(formatBytes(3 * 1024 ** 3)).toBe("3.00 GiB");
  });
});
