import { describe, expect, it, vi } from "vitest";
import type { MemoryEntriesResponse, MemoryEntry } from "../types";
import { AUTO_FOLLOW, isComplete, readPages } from "./pagedListing";

const e = (key: string): MemoryEntry => ({ key, value: null, created_at: "", updated_at: "" });
const hex = (i: number) => i.toString(16).padStart(5, "0");

// server answers like the runtime: keys under `prefix` after `after`, in key
// order, at most `limit`, with next_after on a truncated page. `honourAfter`
// false is a client or runtime that predates the cursor.
function server(keys: string[], honourAfter = true, limit = 1000) {
  const sorted = [...keys].sort();
  return vi.fn(async (prefix: string, after: string | undefined): Promise<MemoryEntriesResponse> => {
    const all = sorted.filter((k) => k.startsWith(prefix) && (!honourAfter || after === undefined || k > after));
    const page = all.slice(0, limit);
    const truncated = all.length > limit;
    return {
      scope: "user",
      scope_id: "alice",
      entries: page.map(e),
      truncated,
      ...(truncated ? { next_after: page[page.length - 1] } : {}),
    };
  });
}

const cacheKeys = Array.from({ length: 1500 }, (_, i) => `cache:${hex(i)}`);
const others = ["memory/fact/a", "memory/fact/b", "prefs/theme", "plain-key", "session-note"];

describe("readPages", () => {
  it("skips past a group cut by the page boundary, so its siblings appear", async () => {
    const list = server([...cacheKeys, ...others]);
    const l = await readPages((after) => list("", after), "", null);
    expect(list.mock.calls).toEqual([
      ["", undefined],
      ["", "cache:￿"],
    ]);
    const keys = l.entries.map((x) => x.key);
    for (const k of others) expect(keys).toContain(k);
    expect(l.partial).toEqual(["cache:"]);
    expect(l.more).toBe(false);
    expect(isComplete(l)).toBe(false);
  });

  it("keeps the parent's prefix while skipping", async () => {
    const list = server([...cacheKeys.map((k) => `a/${k}`), "a/z", "b"]);
    const l = await readPages((after) => list("a/", after), "a/", null);
    expect(list.mock.calls[1]).toEqual(["a/", "a/cache:￿"]);
    expect(l.entries.map((x) => x.key)).toContain("a/z");
  });

  it("stops following after AUTO_FOLLOW extra requests and leaves a cursor", async () => {
    const groups = Array.from({ length: AUTO_FOLLOW + 3 }, (_, g) =>
      Array.from({ length: 1001 }, (_, i) => `g${g}:${hex(i)}`),
    ).flat();
    const list = server(groups);
    const l = await readPages((after) => list("", after), "", null);
    expect(list).toHaveBeenCalledTimes(1 + AUTO_FOLLOW);
    expect(l.more).toBe(true);
    expect(l.stalled).toBe(false);
    expect(l.next).toBe(`g${AUTO_FOLLOW}:￿`);

    // "load more" carries on from there.
    const more = await readPages((after) => list("", after), "", l);
    expect(list.mock.calls[1 + AUTO_FOLLOW]).toEqual(["", `g${AUTO_FOLLOW}:￿`]);
    expect(more.partial).toContain(`g${AUTO_FOLLOW + 1}:`);
  });

  it("stops when the server ignores the cursor instead of asking forever", async () => {
    const list = server([...cacheKeys, ...others], false);
    const l = await readPages((after) => list("", after), "", null);
    expect(list).toHaveBeenCalledTimes(2);
    expect(l.stalled).toBe(true);
    expect(l.more).toBe(true);
    expect(l.entries).toHaveLength(1000);
    // A stalled listing does not read on.
    await readPages((after) => list("", after), "", l);
    expect(list).toHaveBeenCalledTimes(2);
  });

  it("reads a group of plain keys one page per load, from next_after", async () => {
    const list = server(cacheKeys);
    const first = await readPages((after) => list("cache:", after), "cache:", null);
    // The page ends on a plain key, not a group: nothing to skip past.
    expect(list).toHaveBeenCalledTimes(1);
    expect(first.more).toBe(true);
    expect(first.next).toBe(`cache:${hex(999)}`);
    const all = await readPages((after) => list("cache:", after), "cache:", first);
    expect(list.mock.calls[1]).toEqual(["cache:", `cache:${hex(999)}`]);
    expect(all.entries).toHaveLength(1500);
    expect(isComplete(all)).toBe(true);
  });

  it("starts the next read at next_after when the server read past the last key it returned", async () => {
    const fetchPage = vi
      .fn()
      .mockResolvedValueOnce({ scope: "u", scope_id: "a", entries: [e("k1")], truncated: true, next_after: "k5" })
      .mockResolvedValueOnce({ scope: "u", scope_id: "a", entries: [e("k6")], truncated: false });
    const l = await readPages(fetchPage, "", null);
    expect(l.next).toBe("k5");
    await readPages(fetchPage, "", l);
    expect(fetchPage).toHaveBeenLastCalledWith("k5");
  });
});
