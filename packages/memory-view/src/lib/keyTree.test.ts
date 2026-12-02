import { describe, expect, it } from "vitest";
import type { MemoryEntry } from "../types";
import { countLabel, formatCount, keyLevel, keyPath, leafName, parentPrefix, requestPrefix } from "./keyTree";
import { setTime } from "./entryTime";

const e = (key: string): MemoryEntry => ({ key, value: null, created_at: "", updated_at: "" });
const keys = (...ks: string[]) => ks.map(e);

describe("keyLevel", () => {
  it("groups keys into folders on both ':' and '/'", () => {
    const l = keyLevel(keys("doc.chunk:a", "doc.chunk:b", "memory/fact/x", "memory/note", "plain"), "");
    expect(l.folders).toEqual([
      { name: "doc.chunk", prefix: "doc.chunk:", count: 2 },
      { name: "memory", prefix: "memory/", count: 2 },
    ]);
    expect(l.leaves.map((x) => x.key)).toEqual(["plain"]);
  });

  it("builds a deeper level from the same listing, ignoring keys outside it", () => {
    const l = keyLevel(keys("memory/fact/x", "memory/fact/y", "memory/note", "other:z"), "memory/");
    expect(l.folders).toEqual([{ name: "fact", prefix: "memory/fact/", count: 2 }]);
    expect(l.leaves.map((x) => x.key)).toEqual(["memory/note"]);
  });

  it("keeps a separator change inside a folder's name apart: doc.chunk: is not doc.chunks", () => {
    const l = keyLevel(keys("doc.chunk:a", "doc.chunks:b"), "");
    expect(l.folders.map((f) => f.prefix)).toEqual(["doc.chunk:", "doc.chunks:"]);
  });
});

describe("leafName / keyPath / parentPrefix", () => {
  it("shows a key's last segment, and a key ending in a separator whole", () => {
    expect(leafName("doc.chunk:00014ea0615", "doc.chunk:")).toBe("00014ea0615");
    expect(leafName("ns:", "ns:")).toBe("ns:");
  });

  it("splits a key into its folders and its leaf", () => {
    expect(keyPath("memory/fact/x")).toEqual({
      folders: [
        { name: "memory", prefix: "memory/", count: 0 },
        { name: "fact", prefix: "memory/fact/", count: 0 },
      ],
      leaf: "x",
    });
    expect(keyPath("plain")).toEqual({ folders: [], leaf: "plain" });
  });

  it("finds a folder's parent", () => {
    expect(parentPrefix("memory/fact/")).toBe("memory/");
    expect(parentPrefix("doc.chunk:")).toBe("");
    expect(parentPrefix("a:b/")).toBe("a:");
  });
});

describe("requestPrefix", () => {
  it("lists a folder by its own prefix with no filter", () => {
    expect(requestPrefix("doc.chunk:", "")).toBe("doc.chunk:");
    expect(requestPrefix("", "")).toBe("");
  });
  it("uses the narrower of the folder and the filter", () => {
    expect(requestPrefix("", "doc.ch")).toBe("doc.ch");
    expect(requestPrefix("doc.chunk:", "doc.ch")).toBe("doc.chunk:");
    expect(requestPrefix("doc.chunk:", "doc.chunk:0001")).toBe("doc.chunk:0001");
  });
  it("reports a folder outside the filter", () => {
    expect(requestPrefix("memory/", "doc")).toBeNull();
  });
});

describe("counts", () => {
  it("is exact with thousands separators when the listing was complete", () => {
    expect(formatCount(6959, true)).toBe("6,959");
    expect(countLabel(6959, true)).toBe("6,959 keys");
    expect(countLabel(1, true)).toBe("1 key");
  });
  it("is a floor, N+, when the listing was clipped", () => {
    expect(formatCount(1000, false)).toBe("1,000+");
    expect(countLabel(1000, false)).toBe("1,000+ keys");
    expect(countLabel(1, false)).toBe("1+ keys");
  });
});

describe("setTime", () => {
  it("reads Go's zero time as unset", () => {
    expect(setTime("0001-01-01T00:00:00Z")).toBeNull();
    expect(setTime("0001-01-01T00:00:00+00:00")).toBeNull();
    expect(setTime("")).toBeNull();
    expect(setTime(undefined)).toBeNull();
  });
  it("keeps a real time", () => {
    expect(setTime("2027-03-01T12:00:00Z")).toBe("2027-03-01T12:00:00Z");
  });
});
