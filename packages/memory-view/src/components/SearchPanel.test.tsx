// @vitest-environment happy-dom
import { act, createElement, type ReactElement } from "react";
import { type Root, createRoot } from "react-dom/client";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { MemorySearchEntry } from "../types";
import { MemoryDataProvider, type MemoryDataLayer } from "../lib/dataLayer";
import SearchPanel, { defaultSubject, type SearchPanelProps } from "./SearchPanel";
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

const noteHit = (key: string, score = 0.81): MemorySearchEntry => ({
  key,
  value: { said: "value of " + key },
  score,
  rank_score: score / 2,
  embedded_with: { provider: "p", model: "m" },
  kind: "note",
});

function layer(over: Partial<MemoryDataLayer> = {}) {
  const base = {
    listScopes: vi.fn(async () => ({ scopes: [{ name: "user", description: "" }, { name: "agent", description: "" }] })),
    listScopeIDs: vi.fn(async () => ({
      scope: "user",
      scope_ids: [{ scope_id: "alice", key_count: 3, bytes: 10, updated_at: "2026-11-02T10:00:00Z" }],
    })),
    // An open-mode runtime names its caller "default", a subject with no rows.
    whoami: vi.fn(async () => ({ subject: "default", tenant: "" })),
    listUserIds: vi.fn(async () => ["alice", "bob"]),
    embedStats: vi.fn(async () => ({ scope: "user", models: [], total_embedding_bytes: 0 })),
    search: vi.fn(async () => ({ scope: "user", scope_id: "alice", entries: [noteHit("memory/fact/x")], query_embedding_dim: 8, truncated: false })),
    listEntries: vi.fn(async () => ({ scope: "user", scope_id: "alice", entries: [], truncated: false })),
    getEntry: vi.fn(async (_s: string, sid: string, key: string) => ({
      scope: "user",
      scope_id: sid,
      entry: { key, value: { said: "value of " + key }, created_at: "2026-11-01T10:00:00Z", updated_at: "2026-11-01T10:00:00Z" },
    })),
    getChunk: vi.fn(async (_s: string, id: string) => ({ id, document_id: "doc1", title: "Heading", body: "chunk text", revision: 1 })),
    getEdges: vi.fn(async () => ({ edges: [], truncated: false })),
  };
  const all = { ...base, ...over };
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

const mountPanel = (data: MemoryDataLayer, props: SearchPanelProps = {}) =>
  mountEl(createElement(MemoryDataProvider, { value: data, children: createElement(SearchPanel, props) }));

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

async function type(input: HTMLInputElement, value: string) {
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, value);
    input.dispatchEvent(new Event("input", { bubbles: true }));
  });
}

async function search(el: HTMLElement, q: string) {
  await type(el.querySelector<HTMLInputElement>('input[aria-label="Search query"]')!, q);
  await act(async () => {
    el.querySelector("form")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
  });
}

const subject = (el: HTMLElement) => el.querySelector<HTMLInputElement>('input[aria-label="Subject"]')!.value;
const button = (el: HTMLElement, label: string) =>
  Array.from(el.querySelectorAll("button")).find((b) => b.textContent === label || b.getAttribute("aria-label") === label);
const crumbs = (el: HTMLElement) => Array.from(el.querySelectorAll(".mv-crumbs li")).map((n) => n.textContent);

describe("defaultSubject", () => {
  it("never starts on a subject that does not exist", () => {
    expect(defaultSubject("user", "default", ["alice"], ["alice", "bob"])).toBe("alice");
    expect(defaultSubject("user", "default", ["default", "alice"], [])).toBe("default");
    expect(defaultSubject("user", "bob", ["alice"], ["bob"])).toBe("bob");
    expect(defaultSubject("agent", undefined, [], ["planner"])).toBe("planner");
    expect(defaultSubject("tenant", "x", ["x"], [])).toBe("");
    expect(defaultSubject("user", "default", [], [])).toBe("");
  });
});

describe("SearchPanel empty states", () => {
  it("says what will be searched before a query, on a real subject", async () => {
    const { data } = layer();
    const el = await mountPanel(data);
    await until(() => subject(el) === "alice", "the default subject");
    expect(el.textContent).toContain("Searches the facts, notes and documents of user › alice by meaning.");
  });

  it("says plainly when there is no embedder, and disables the field", async () => {
    const { data } = layer({
      embedStats: vi.fn(async () => {
        throw new Error("503");
      }) as unknown as MemoryDataLayer["embedStats"],
    });
    const el = await mountPanel(data);
    await until(() => (el.textContent ?? "").includes("needs an embedder"), "the no-embedder state");
    expect(el.querySelector<HTMLInputElement>('input[aria-label="Search query"]')!.disabled).toBe(true);
  });

  it("treats the server's search_unavailable as no embedder", async () => {
    const { data } = layer({
      search: vi.fn(async () => {
        throw new Error('{"error":"search_unavailable"}');
      }) as unknown as MemoryDataLayer["search"],
    });
    const el = await mountPanel(data);
    await until(() => subject(el) === "alice", "the default subject");
    await search(el, "tea");
    await until(() => (el.textContent ?? "").includes("needs an embedder"), "the no-embedder state");
    expect(el.querySelector(".err")).toBeNull();
  });

  it("says when nothing matched", async () => {
    const { data } = layer({
      search: vi.fn(async () => ({ scope: "user", scope_id: "alice", entries: [], query_embedding_dim: 8, truncated: false })) as unknown as MemoryDataLayer["search"],
    });
    const el = await mountPanel(data);
    await until(() => subject(el) === "alice", "the default subject");
    await search(el, "tea");
    await until(() => (el.textContent ?? "").includes("No results for “tea”."), "the no-results state");
  });
});

describe("SearchPanel results", () => {
  it("lists a hit as one line with its score, and shows it in the detail", async () => {
    const { data, fns } = layer();
    const el = await mountPanel(data);
    await until(() => subject(el) === "alice", "the default subject");
    await search(el, "tea");
    expect(fns.search).toHaveBeenCalledWith({ query: "tea", scope: "user", scopeId: "alice", sources: undefined });
    await until(() => !!el.querySelector('[role="treeitem"]'), "the result");
    const item = el.querySelector<HTMLElement>('[role="treeitem"]')!;
    expect(item.querySelector(".etree-name")?.textContent).toBe("x");
    expect(item.querySelector(".etree-row")?.getAttribute("title")).toBe("memory/fact/x");
    expect(item.querySelector(".etree-count")?.getAttribute("aria-label")).toBe("score 0.810");

    await click(item.querySelector(".etree-row"));
    expect(crumbs(el)).toEqual(["user", "alice", "memory", "fact", "x"]);
    expect(el.querySelector(".mv-json")?.textContent).toContain("value of memory/fact/x");
  });

  it("offers Open in Documents on a chunk hit once its document is known", async () => {
    const onOpenDocument = vi.fn();
    const { data } = layer({
      search: vi.fn(async () => ({
        scope: "user",
        scope_id: "alice",
        entries: [{ ...noteHit("doc.chunk:c1"), kind: "document", chunk_id: "c1", document: "Guide", title: "Heading" }],
        query_embedding_dim: 8,
        truncated: false,
      })) as unknown as MemoryDataLayer["search"],
    });
    const el = await mountPanel(data, { onOpenDocument });
    await until(() => subject(el) === "alice", "the default subject");
    await search(el, "tea");
    await until(() => !!el.querySelector('[role="treeitem"]'), "the result");
    await click(el.querySelector('[role="treeitem"] .etree-row'));
    expect(crumbs(el)).toEqual(["user", "alice", "Guide", "Heading"]);
    await until(() => !!button(el, "Open in Documents"), "the action");
    await click(button(el, "Open in Documents"));
    expect(onOpenDocument).toHaveBeenCalledWith("doc1", "c1", "user");
  });

  it("opens a memory hit in the Entries tab with the key selected", async () => {
    const { data, fns } = layer();
    const el = await mountEl(createElement(MemoryView, { dataLayer: data, defaultTab: "search" }));
    await until(() => subject(el) === "alice", "the default subject");
    await search(el, "tea");
    await until(() => !!el.querySelector('[role="treeitem"]'), "the result");
    await click(el.querySelector('[role="treeitem"] .etree-row'));
    await click(button(el, "Open in Entries"));
    expect(el.querySelector('[role="tab"][aria-selected="true"]')?.textContent).toBe("Entries");
    await until(() => crumbs(el).join("/") === "user/alice/memory/fact/x", "the key in Entries");
    expect(fns.getEntry).toHaveBeenCalledWith("user", "alice", "memory/fact/x");
    expect(el.querySelector(".mv-json")?.textContent).toContain("value of memory/fact/x");
  });
});
