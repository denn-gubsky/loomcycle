// @vitest-environment happy-dom
import { act, createElement, type ReactElement } from "react";
import { type Root, createRoot } from "react-dom/client";
import { afterEach, describe, expect, it, vi } from "vitest";
import { MemoryDataProvider, type MemoryDataLayer } from "../lib/dataLayer";
import type { ChangeFamily, ChangeFeedFrame, MemoryChangeRow } from "../lib/changeFeed";
import ChangeFeedPanel from "./ChangeFeedPanel";
import MemoryView from "../MemoryView";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let mounted: { root: Root; el: HTMLElement } | null = null;

afterEach(() => {
  if (mounted) {
    act(() => mounted!.root.unmount());
    mounted.el.remove();
    mounted = null;
  }
  try {
    localStorage.clear();
  } catch {
    // no storage in this environment
  }
});

const change = (seq: number, type: MemoryChangeRow["type"], at: string, over: Partial<MemoryChangeRow> = {}): MemoryChangeRow => ({
  seq,
  type,
  scope: "user",
  scope_id: "alice",
  at,
  ...over,
});

const ROWS: Record<ChangeFamily, MemoryChangeRow[]> = {
  memory: [
    change(1, "memory.set", "2026-12-02T10:00:00Z", { key: "memory/fact/a" }),
    change(2, "memory.delete", "2026-12-02T10:02:00Z", { key: "memory/fact/b" }),
  ],
  documents: [change(7, "document.chunk.updated", "2026-12-02T10:01:00Z", { chunk_id: "c1234567890abcdef" })],
};

// feed streams a status frame and the family's rows, then stays open until
// its signal aborts, like a live SSE tail.
function feed(enabled = true) {
  return vi.fn((family: ChangeFamily, opts?: { signal?: AbortSignal }) =>
    (async function* (): AsyncGenerator<ChangeFeedFrame> {
      yield { kind: "status", status: { enabled, since: 0 } };
      if (!enabled) return;
      for (const c of ROWS[family]) yield { kind: "change", change: c };
      await new Promise<void>((resolve) => opts?.signal?.addEventListener("abort", () => resolve()));
    })(),
  );
}

function layer(over: Partial<MemoryDataLayer> = {}) {
  const all = {
    streamChanges: feed(),
    listScopes: vi.fn(async () => ({ scopes: [{ name: "user", description: "" }] })),
    listScopeIDs: vi.fn(async () => ({
      scope: "user",
      scope_ids: [{ scope_id: "alice", key_count: 3, bytes: 10, updated_at: "2026-11-02T10:00:00Z" }],
    })),
    listEntries: vi.fn(async () => ({ scope: "user", scope_id: "alice", entries: [], truncated: false })),
    embedStats: vi.fn(async () => {
      throw new Error("503");
    }),
    getEntry: vi.fn(async (_s: string, sid: string, key: string) => ({
      scope: "user",
      scope_id: sid,
      entry: { key, value: { v: key }, created_at: "2026-11-01T10:00:00Z", updated_at: "2026-11-01T10:00:00Z" },
    })),
    ...over,
  };
  return { data: all as unknown as MemoryDataLayer, fns: all };
}

async function mountEl(element: ReactElement): Promise<HTMLElement> {
  const el = document.createElement("div");
  document.body.appendChild(el);
  const root = createRoot(el);
  await act(async () => {
    root.render(element);
  });
  mounted = { root, el };
  return el;
}

const mountPanel = (data: MemoryDataLayer) =>
  mountEl(createElement(MemoryDataProvider, { value: data, children: createElement(ChangeFeedPanel) }));

async function until(cond: () => boolean, what: string) {
  for (let i = 0; i < 100; i++) {
    if (cond()) return;
    await act(async () => {
      await new Promise((r) => setTimeout(r, 5));
    });
  }
  throw new Error(`timed out waiting for ${what}`);
}

async function click(n: Element | null | undefined) {
  if (!n) throw new Error("nothing to click");
  await act(async () => {
    n.dispatchEvent(new MouseEvent("click", { bubbles: true }));
  });
}

const options = (el: HTMLElement) => Array.from(el.querySelectorAll<HTMLElement>('[role="option"]'));
const button = (el: HTMLElement, label: string) =>
  Array.from(el.querySelectorAll("button")).find((b) => b.textContent === label || b.getAttribute("aria-label") === label);
const crumbs = (el: HTMLElement) => Array.from(el.querySelectorAll(".mv-crumbs li")).map((n) => n.textContent);

describe("ChangeFeedPanel", () => {
  it("lists changes newest first, one line each, with the op marked", async () => {
    const { data } = layer();
    const el = await mountPanel(data);
    await until(() => options(el).length === 3, "the changes");
    expect(options(el).map((o) => o.dataset.id)).toEqual([
      "memory.delete:2",
      "document.chunk.updated:7",
      "memory.set:1",
    ]);
    expect(options(el)[0].querySelector(".mv-op-delete")).not.toBeNull();
    expect(options(el)[0].querySelector("time")?.getAttribute("title")).toBe("2026-12-02T10:02:00Z");
    expect(el.querySelector(".mv-list-meta")?.textContent).toBe("3 shown");
    expect(el.querySelector(".mv-badge")?.textContent).toBe("live");
  });

  it("shows the selected change's coordinates and never reads a value", async () => {
    const { data, fns } = layer();
    const el = await mountPanel(data);
    await until(() => options(el).length === 3, "the changes");
    await click(options(el)[2]);
    expect(options(el)[2].getAttribute("aria-selected")).toBe("true");
    const dts = Array.from(el.querySelectorAll(".mv-meta-grid dt")).map((n) => n.textContent);
    expect(dts).toEqual(["seq", "time", "type", "family", "scope", "subject", "key"]);
    expect(crumbs(el)).toEqual(["user", "alice", "memory", "fact", "a"]);
    expect(fns.getEntry).not.toHaveBeenCalled();
    expect(fns.listEntries).not.toHaveBeenCalled();
  });

  it("pauses and resumes the tail", async () => {
    const stream = feed();
    const { data } = layer({ streamChanges: stream as unknown as MemoryDataLayer["streamChanges"] });
    const el = await mountPanel(data);
    await until(() => options(el).length === 3, "the changes");
    const signal = (stream.mock.calls[0][1] as { signal: AbortSignal }).signal;
    await click(button(el, "Pause the feed"));
    expect(signal.aborted).toBe(true);
    expect(el.querySelector(".mv-badge")?.textContent).toBe("paused");
    // What arrived stays on screen while paused.
    expect(options(el)).toHaveLength(3);
    await click(button(el, "Resume the feed"));
    expect(stream).toHaveBeenCalledTimes(4);
    await until(() => el.querySelector(".mv-badge")?.textContent === "live", "live again");
  });

  it("explains a feed that is off, and how to turn it on", async () => {
    const { data } = layer({ streamChanges: feed(false) as unknown as MemoryDataLayer["streamChanges"] });
    const el = await mountPanel(data);
    await until(() => el.querySelector(".mv-badge")?.textContent === "feed off", "the off state");
    expect(el.querySelector(".mv-tree-empty")?.textContent).toContain("LOOMCYCLE_MEMORY_CHANGES_ENABLED=1");
    expect(button(el, "Pause the feed")?.disabled).toBe(true);
  });
});

describe("ChangeFeedPanel open in Entries", () => {
  it("selects a set key in the Entries tab", async () => {
    const { data, fns } = layer();
    const el = await mountEl(createElement(MemoryView, { dataLayer: data, defaultTab: "activity" }));
    await until(() => options(el).length === 3, "the changes");
    await click(options(el).find((o) => o.dataset.id === "memory.set:1"));
    await click(button(el, "Open in Entries"));
    expect(el.querySelector('[role="tab"][aria-selected="true"]')?.textContent).toBe("Entries");
    await until(() => crumbs(el).join("/") === "user/alice/memory/fact/a", "the key");
    expect(fns.getEntry).toHaveBeenCalledWith("user", "alice", "memory/fact/a");
  });

  it("opens a deleted key's folder and says the key is gone", async () => {
    const { data, fns } = layer();
    const el = await mountEl(createElement(MemoryView, { dataLayer: data, defaultTab: "activity" }));
    await until(() => options(el).length === 3, "the changes");
    await click(options(el).find((o) => o.dataset.id === "memory.delete:2"));
    await click(button(el, "Open in Entries"));
    await until(() => crumbs(el).join("/") === "user/alice/memory/fact", "the folder");
    expect(el.querySelector(".mv-notice")?.textContent).toContain("memory/fact/b no longer exists");
    expect(fns.getEntry).not.toHaveBeenCalled();
  });

  it("offers nothing to open for a document change", async () => {
    const { data } = layer();
    const el = await mountEl(createElement(MemoryView, { dataLayer: data, defaultTab: "activity" }));
    await until(() => options(el).length === 3, "the changes");
    await click(options(el).find((o) => o.dataset.id === "document.chunk.updated:7"));
    expect(button(el, "Open in Entries")).toBeUndefined();
    const dts = Array.from(el.querySelectorAll(".mv-meta-grid dt")).map((n) => n.textContent);
    expect(dts).toContain("chunk");
  });
});
