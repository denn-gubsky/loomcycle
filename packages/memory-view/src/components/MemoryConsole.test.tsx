// @vitest-environment happy-dom
import { act, createElement } from "react";
import { type Root, createRoot } from "react-dom/client";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { MemoryEntry } from "../types";
import { MemoryDataProvider, type MemoryDataLayer } from "../lib/dataLayer";
import MemoryConsole from "./MemoryConsole";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let mounted: { root: Root; el: HTMLElement } | null = null;

afterEach(() => {
  if (mounted) {
    act(() => mounted!.root.unmount());
    mounted.el.remove();
    mounted = null;
  }
  vi.restoreAllMocks();
  try {
    localStorage.clear();
  } catch {
    // no storage in this environment
  }
});

const entry = (key: string, over: Partial<MemoryEntry> = {}): MemoryEntry => ({
  key,
  value: { note: key },
  created_at: "2026-11-01T10:00:00Z",
  updated_at: "2026-11-02T10:00:00Z",
  ...over,
});

// layer builds a data layer whose listEntries answers from `byPrefix` (the
// request's prefix, "" for none) and records every call.
function layer(
  byPrefix: Record<string, { entries: MemoryEntry[]; truncated?: boolean }>,
  over: Partial<MemoryDataLayer> = {},
) {
  const listEntries = vi.fn(async (_scope: string, scopeId: string, opts?: { prefix?: string; limit?: number }) => {
    const hit = byPrefix[opts?.prefix ?? ""] ?? { entries: [] };
    return { scope: "user", scope_id: scopeId, entries: hit.entries, truncated: hit.truncated ?? false };
  });
  const base = {
    listScopes: vi.fn(async () => ({ scopes: [{ name: "user", description: "" }, { name: "agent", description: "" }] })),
    listScopeIDs: vi.fn(async () => ({
      scope: "user",
      scope_ids: [{ scope_id: "alice", key_count: 6959, bytes: 751_000, updated_at: "2026-11-02T10:00:00Z" }],
    })),
    listEntries,
    deleteEntry: vi.fn(async () => undefined),
    // Vectors not configured: the runtime 503s embed_stats.
    embedStats: vi.fn(async () => {
      throw new Error("503");
    }),
    reembed: vi.fn(async () => ({
      scope: "user",
      scope_id: "alice",
      dry_run: true,
      rows_to_reembed: 0,
      sample_keys: [],
      current_embedder: { provider: "p", model: "m", dimension: 8 },
    })),
  };
  return { listEntries, data: { ...base, ...over } as unknown as MemoryDataLayer, base };
}

async function mount(data: MemoryDataLayer): Promise<HTMLElement> {
  const el = document.createElement("div");
  document.body.appendChild(el);
  const root = createRoot(el);
  await act(async () => {
    root.render(createElement(MemoryDataProvider, { value: data, children: createElement(MemoryConsole) }));
  });
  mounted = { root, el };
  return el;
}

// until waits for the console's async loads to land.
async function until(cond: () => boolean, what: string) {
  for (let i = 0; i < 100; i++) {
    if (cond()) return;
    await act(async () => {
      await new Promise((r) => setTimeout(r, 5));
    });
  }
  throw new Error(`timed out waiting for ${what}`);
}

// byText is the deepest element whose whole text is `text` — so a test reads
// the same whatever markup wraps a label.
function byText(el: HTMLElement, text: string): HTMLElement | undefined {
  return Array.from(el.querySelectorAll<HTMLElement>("*"))
    .filter((n) => n.textContent?.trim() === text)
    .pop();
}

async function click(n: Element | null | undefined) {
  if (!n) throw new Error("nothing to click");
  await act(async () => {
    n.dispatchEvent(new MouseEvent("click", { bubbles: true }));
  });
}

function row(el: HTMLElement, name: string): HTMLElement {
  const item = Array.from(el.querySelectorAll<HTMLElement>('[role="treeitem"]')).find(
    (li) => li.querySelector(":scope > .etree-row > .etree-name")?.textContent === name,
  );
  if (!item) throw new Error(`no row named ${name}`);
  return item;
}
const hasRow = (el: HTMLElement, name: string) =>
  Array.from(el.querySelectorAll('[role="treeitem"] > .etree-row > .etree-name')).some((n) => n.textContent === name);
const countOf = (item: HTMLElement) => item.querySelector(":scope > .etree-row > .etree-count");

describe("MemoryConsole expiry", () => {
  // The runtime sends Go's zero time for "no expiry". Reading any non-empty
  // expires_at as a TTL marked every key and showed "expires 0001-01-01…".
  it("treats a zero expires_at as no expiry: no ttl mark, no expires line", async () => {
    const { data } = layer({ "": { entries: [entry("plainkey", { expires_at: "0001-01-01T00:00:00Z" })] } });
    const el = await mount(data);
    await until(() => !!byText(el, "alice"), "the subject");
    await click(byText(el, "alice"));
    await until(() => !!byText(el, "plainkey"), "the key");
    await click(byText(el, "plainkey"));
    await until(() => (el.textContent ?? "").includes("note"), "the value");
    expect(el.textContent).not.toContain("0001-01-01");
    const words = Array.from(el.querySelectorAll("*")).map((n) => n.textContent?.trim().toLowerCase());
    expect(words).not.toContain("ttl");
    expect(words).not.toContain("expires");
  });

  it("marks a key that really expires and shows when", async () => {
    const { data } = layer({ "": { entries: [entry("soon", { expires_at: "2027-01-01T00:00:00Z" })] } });
    const el = await mount(data);
    await until(() => hasRow(el, "alice"), "the subject");
    await click(row(el, "alice").querySelector(".etree-row"));
    await until(() => hasRow(el, "soon"), "the key");
    expect(row(el, "soon").querySelector(".mv-mark-ttl")?.getAttribute("title")).toBe("expires 2027-01-01T00:00:00Z");
    await click(row(el, "soon").querySelector(".etree-row"));
    const dts = Array.from(el.querySelectorAll(".mv-meta-grid dt")).map((n) => n.textContent);
    expect(dts).toContain("expires");
  });
});

describe("MemoryConsole tree", () => {
  it("shows the subject's exact count, and a clipped folder's count as a floor", async () => {
    const chunks = Array.from({ length: 1000 }, (_, i) => entry(`doc.chunk:${String(i).padStart(5, "0")}`));
    const { data, listEntries } = layer({ "": { entries: chunks, truncated: true } });
    const el = await mount(data);
    await until(() => hasRow(el, "alice"), "the subject");
    const alice = countOf(row(el, "alice"));
    expect(alice?.textContent).toBe("6,959");
    expect(alice?.getAttribute("aria-label")).toBe("6,959 keys");

    await click(row(el, "alice").querySelector(".etree-row"));
    await until(() => hasRow(el, "doc.chunk"), "the folder");
    expect(listEntries).toHaveBeenCalledWith("user", "alice", { prefix: undefined, limit: 1000 });
    const folder = countOf(row(el, "doc.chunk"));
    expect(folder?.textContent).toBe("1,000+");
    expect(folder?.getAttribute("aria-label")).toBe("1,000+ keys");
    // This fake, like a client or runtime older than the cursor, ignores
    // `after` and repeats the first page: the tree asks once more, sees no
    // progress and stops, with no "load more" to loop on.
    expect(listEntries).toHaveBeenCalledTimes(2);
    expect(listEntries.mock.calls[1][2]).toEqual({ prefix: undefined, limit: 1000, after: "doc.chunk:￿" });
    expect(el.textContent).toContain("more keys not shown — narrow with the filter");
    expect(el.querySelector(".mv-more-btn")).toBeNull();
  });

  it("lists an opened folder by its own prefix when its parent's listing was clipped", async () => {
    const { data, listEntries } = layer({
      "": { entries: [entry("doc.chunk:a"), entry("doc.chunk:b")], truncated: true },
      "doc.chunk:": { entries: [entry("doc.chunk:a"), entry("doc.chunk:b"), entry("doc.chunk:c")] },
    });
    const el = await mount(data);
    await until(() => hasRow(el, "alice"), "the subject");
    await click(row(el, "alice").querySelector(".etree-row"));
    await until(() => hasRow(el, "doc.chunk"), "the folder");
    await click(row(el, "doc.chunk").querySelector(".etree-caret"));
    await until(() => hasRow(el, "c"), "the folder's keys");
    expect(listEntries).toHaveBeenCalledWith("user", "alice", { prefix: "doc.chunk:", limit: 1000 });
    // Its own listing was complete, so its count is now exact.
    expect(countOf(row(el, "doc.chunk"))?.textContent).toBe("3");
    // A leaf shows its last segment; the full key is in its title.
    expect(row(el, "c").querySelector(".etree-row")?.getAttribute("title")).toBe("doc.chunk:c");
  });

  it("builds a folder from a complete parent listing without asking again", async () => {
    const { data, listEntries } = layer({
      "": { entries: [entry("memory/fact/x"), entry("memory/fact/y"), entry("memory/note")] },
    });
    const el = await mount(data);
    await until(() => hasRow(el, "alice"), "the subject");
    await click(row(el, "alice").querySelector(".etree-row"));
    await until(() => hasRow(el, "memory"), "the folder");
    await click(row(el, "memory").querySelector(".etree-caret"));
    await until(() => hasRow(el, "fact"), "the subfolder");
    expect(countOf(row(el, "fact"))?.textContent).toBe("2");
    expect(hasRow(el, "note")).toBe(true);
    expect(listEntries.mock.calls.map((c) => c[2]?.prefix)).toEqual([undefined]);
  });

  it("sends the filter to the server as the prefix", async () => {
    const { data, listEntries } = layer({ "doc.ch": { entries: [entry("doc.chunk:a")] } });
    const el = await mount(data);
    await until(() => hasRow(el, "alice"), "the subject");
    await click(row(el, "alice").querySelector(".etree-row"));
    const input = el.querySelector<HTMLInputElement>('input[aria-label="Filter keys by prefix"]')!;
    await act(async () => {
      const set = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!;
      set.call(input, "doc.ch");
      input.dispatchEvent(new Event("input", { bubbles: true }));
    });
    await until(() => listEntries.mock.calls.some((c) => c[2]?.prefix === "doc.ch"), "the filtered listing");
    await until(() => hasRow(el, "doc.chunk"), "the filtered folder");
  });
});

// cursorLayer answers like a runtime with the `after` cursor: keys under the
// prefix after `after`, a page of at most 1,000, next_after on a clipped page.
function cursorLayer(keys: string[]) {
  const sorted = [...keys].sort();
  const listEntries = vi.fn(
    async (_scope: string, scopeId: string, opts?: { prefix?: string; limit?: number; after?: string }) => {
      const all = sorted.filter(
        (k) => k.startsWith(opts?.prefix ?? "") && (opts?.after === undefined || k > opts.after),
      );
      const page = all.slice(0, opts?.limit ?? 1000);
      const truncated = all.length > page.length;
      return {
        scope: "user",
        scope_id: scopeId,
        entries: page.map((k) => entry(k)),
        truncated,
        ...(truncated ? { next_after: page[page.length - 1] } : {}),
      };
    },
  );
  const { data } = layer({}, { listEntries: listEntries as unknown as MemoryDataLayer["listEntries"] });
  return { data, listEntries };
}

describe("MemoryConsole paging", () => {
  const cache = Array.from({ length: 1500 }, (_, i) => `cache:${i.toString(16).padStart(5, "0")}`);
  const rest = ["memory/fact/a", "prefs/theme", "plain-key", "session-note"];

  it("skips past a 1,000-key group so the keys after it appear", async () => {
    const { data, listEntries } = cursorLayer([...cache, ...rest]);
    const el = await mount(data);
    await until(() => hasRow(el, "alice"), "the subject");
    await click(row(el, "alice").querySelector(".etree-row"));
    await until(() => hasRow(el, "session-note"), "the keys after the big group");
    expect(listEntries).toHaveBeenCalledWith("user", "alice", { prefix: undefined, limit: 1000, after: "cache:￿" });
    for (const name of ["memory", "prefs", "plain-key"]) expect(hasRow(el, name)).toBe(true);
    // The group was cut by the page: a floor. The others were seen whole.
    expect(countOf(row(el, "cache"))?.getAttribute("aria-label")).toBe("1,000+ keys");
    expect(countOf(row(el, "memory"))?.textContent).toBe("1");
    expect(el.querySelector(".mv-more-btn")).toBeNull();
  });

  it("pages an opened group with load more, from next_after, until its count is exact", async () => {
    const { data, listEntries } = cursorLayer([...cache, ...rest]);
    const el = await mount(data);
    await until(() => hasRow(el, "alice"), "the subject");
    await click(row(el, "alice").querySelector(".etree-row"));
    await until(() => hasRow(el, "cache"), "the group");
    await click(row(el, "cache").querySelector(".etree-caret"));
    await until(() => !!el.querySelector(".mv-more-btn"), "load more");
    expect(listEntries).toHaveBeenCalledWith("user", "alice", { prefix: "cache:", limit: 1000 });
    expect(countOf(row(el, "cache"))?.textContent).toBe("1,000+");

    await click(el.querySelector(".mv-more-btn"));
    await until(() => countOf(row(el, "cache"))?.textContent === "1,500", "the whole group");
    expect(listEntries).toHaveBeenLastCalledWith("user", "alice", { prefix: "cache:", limit: 1000, after: "cache:003e7" });
    expect(hasRow(el, "005db")).toBe(true);
    expect(el.querySelector(".mv-more-btn")).toBeNull();
  });
});

describe("MemoryConsole detail", () => {
  it("shows a key with a breadcrumb, meta grid and value, and deletes it", async () => {
    const { data } = layer({ "": { entries: [entry("memory/fact/x")] } });
    const el = await mount(data);
    await until(() => hasRow(el, "alice"), "the subject");
    await click(row(el, "alice").querySelector(".etree-row"));
    await until(() => hasRow(el, "memory"), "memory");
    await click(row(el, "memory").querySelector(".etree-row"));
    await until(() => hasRow(el, "fact"), "fact");
    await click(row(el, "fact").querySelector(".etree-row"));
    await until(() => hasRow(el, "x"), "x");
    await click(row(el, "x").querySelector(".etree-row"));

    const crumbs = Array.from(el.querySelectorAll(".mv-crumbs li")).map((n) => n.textContent);
    expect(crumbs).toEqual(["user", "alice", "memory", "fact", "x"]);
    expect(el.querySelector(".mv-crumbs li.current")?.textContent).toBe("x");
    expect(el.querySelector(".mv-json")?.textContent).toBe(JSON.stringify({ note: "memory/fact/x" }, null, 2));
    expect(row(el, "x").getAttribute("aria-selected")).toBe("true");

    // A folder crumb selects that folder.
    await click(Array.from(el.querySelectorAll(".mv-crumbs button")).find((b) => b.textContent === "fact"));
    expect(el.querySelector(".mv-crumbs li.current")?.textContent).toBe("fact");
    await click(row(el, "x").querySelector(".etree-row"));

    // happy-dom has no confirm(); the delete asks first.
    window.confirm = vi.fn(() => true);
    await click(byText(el, "Delete"));
    expect(data.deleteEntry).toHaveBeenCalledWith("user", "alice", "memory/fact/x");
  });

  it("opens the edit modal on the key's entry", async () => {
    const { data } = layer({ "": { entries: [entry("k1")] } });
    const el = await mount(data);
    await until(() => hasRow(el, "alice"), "the subject");
    await click(row(el, "alice").querySelector(".etree-row"));
    await until(() => hasRow(el, "k1"), "the key");
    await click(row(el, "k1").querySelector(".etree-row"));
    await click(byText(el, "Edit"));
    expect(el.querySelector(".modal")).not.toBeNull();
  });

  it("shows a subject's size and its embedding maintenance", async () => {
    const reembed = vi.fn(async () => ({
      scope: "user",
      scope_id: "alice",
      dry_run: true,
      rows_to_reembed: 3,
      sample_keys: ["a"],
      current_embedder: { provider: "openai", model: "small", dimension: 8 },
    }));
    const { data } = layer(
      { "": { entries: [entry("k1")] } },
      {
        embedStats: vi.fn(async () => ({
          scope: "user",
          models: [{ provider: "openai", model: "small", dimension: 8, row_count: 12 }],
          total_embedding_bytes: 0,
        })) as unknown as MemoryDataLayer["embedStats"],
        reembed: reembed as unknown as MemoryDataLayer["reembed"],
      },
    );
    const el = await mount(data);
    await until(() => hasRow(el, "alice"), "the subject");
    await click(row(el, "alice").querySelector(".etree-row"));
    await until(() => !!byText(el, "reembed plan"), "the maintenance actions");
    const meta = Array.from(el.querySelectorAll(".mv-meta-grid dd")).map((n) => n.textContent);
    expect(meta).toContain("6,959 keys");
    expect(el.querySelector(".embed-badge")?.textContent).toContain("openai/small");
    await click(byText(el, "reembed plan"));
    expect(reembed).toHaveBeenCalledWith("user", "alice", { dryRun: true });
    await until(() => (el.textContent ?? "").includes("would be re-embedded"), "the plan");
  });

  it("collapses the tree to a rail and opens it again", async () => {
    const { data } = layer({ "": { entries: [] } });
    const el = await mount(data);
    await until(() => hasRow(el, "alice"), "the subject");
    await click(el.querySelector('[aria-label="Collapse the entries tree"]'));
    expect(el.querySelector(".splitter-left")?.hasAttribute("hidden")).toBe(true);
    const rail = el.querySelector(".mv-rail-button");
    expect(rail?.getAttribute("aria-label")).toBe("Show the entries tree, 1 subject");
    await click(rail);
    expect(el.querySelector(".splitter-left")?.hasAttribute("hidden")).toBe(false);
  });
});

// RFC HW P4b: a key's previous value. Undo restores it (asking first, showing
// what it will bring back); after a delete, the notice offers it at once.
describe("MemoryConsole undo", () => {
  async function openX(el: HTMLElement) {
    await until(() => hasRow(el, "alice"), "the subject");
    await click(row(el, "alice").querySelector(".etree-row"));
    await until(() => hasRow(el, "x"), "x");
    await click(row(el, "x").querySelector(".etree-row"));
  }

  it("restores the previous value after asking, and says when there is none", async () => {
    const getPreviousEntry = vi
      .fn()
      .mockResolvedValueOnce({ scope: "user", scope_id: "alice", entry: { key: "x", value: "old text" }, replaced_at: "t", deleted: false })
      .mockResolvedValueOnce(null);
    const restoreEntry = vi.fn(async () => ({ scope: "user", scope_id: "alice", entry: { key: "x", value: "old text" } }) as never);
    const { data } = layer({ "": { entries: [entry("x")] } }, { getPreviousEntry, restoreEntry });
    const el = await mount(data);
    await openX(el);
    const ask = vi.fn((_message?: string) => true);
    window.confirm = ask;
    await click(byText(el, "Undo last change"));
    await until(() => restoreEntry.mock.calls.length === 1, "the restore");
    expect(String(ask.mock.calls[0]?.[0])).toContain("old text");
    expect(restoreEntry).toHaveBeenCalledWith("user", "alice", "x");
    await click(byText(el, "Undo last change"));
    await until(() => (el.textContent ?? "").includes("has no previous value"), "the no-previous notice");
    expect(restoreEntry).toHaveBeenCalledTimes(1);
  });

  it("offers undo after a delete", async () => {
    const restoreEntry = vi.fn(async () => ({ scope: "user", scope_id: "alice", entry: { key: "x", value: 1 } }) as never);
    const { data } = layer({ "": { entries: [entry("x")] } }, { getPreviousEntry: vi.fn(), restoreEntry });
    const el = await mount(data);
    await openX(el);
    window.confirm = vi.fn(() => true);
    await click(byText(el, "Delete"));
    await until(() => (el.textContent ?? "").includes("Deleted x"), "the deleted notice");
    await click(byText(el, "Undo"));
    await until(() => restoreEntry.mock.calls.length === 1, "the restore");
    expect(restoreEntry).toHaveBeenCalledWith("user", "alice", "x");
  });

  it("offers no undo when the data layer cannot restore", async () => {
    const { data } = layer({ "": { entries: [entry("x")] } });
    const el = await mount(data);
    await openX(el);
    expect(Array.from(el.querySelectorAll("button")).some((b) => b.textContent === "Undo last change")).toBe(false);
  });
});
