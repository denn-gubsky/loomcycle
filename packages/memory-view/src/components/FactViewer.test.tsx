// @vitest-environment happy-dom
import { act, createElement } from "react";
import { type Root, createRoot } from "react-dom/client";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { FactRow } from "../types";
import { MemoryDataProvider, type MemoryDataLayer } from "../lib/dataLayer";
import FactViewer, { type FactViewerProps } from "./FactViewer";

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

const fact = (id: string, title: string, over: Partial<FactRow> = {}): FactRow => ({
  id,
  document_id: "doc1",
  position: 0,
  title,
  type: "person",
  revision: 1,
  entity: { retired: false },
  ...over,
});

function layer() {
  const listFacts = vi.fn(async () => ({
    facts: [fact("f1", "Ada runs the platform team"), fact("f2", "Bob likes tea", { entity: { retired: true } })],
    count: 2,
    truncated: false,
  }));
  const getChunk = vi.fn(async (_scope: string, id: string) => ({
    id,
    document_id: "doc1",
    title: id === "f1" ? "Ada runs the platform team" : "Bob likes tea",
    type: "person",
    body: "body of " + id,
    entity: { retired: false, origin: "operator", confidence: 0.9 },
  }));
  const data = {
    listFacts,
    getChunk,
    getEdges: vi.fn(async () => ({ edges: [], truncated: false })),
    verificationStats: vi.fn(async () => {
      throw new Error("older runtime");
    }),
    remember: vi.fn(async () => ({})),
  } as unknown as MemoryDataLayer;
  return { data, listFacts, getChunk };
}

async function mount(data: MemoryDataLayer, props: FactViewerProps = {}): Promise<HTMLElement> {
  const el = document.createElement("div");
  document.body.appendChild(el);
  const root = createRoot(el);
  await act(async () => {
    root.render(createElement(MemoryDataProvider, { value: data, children: createElement(FactViewer, props) }));
  });
  mounted = { root, el };
  return el;
}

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

const button = (el: HTMLElement, label: string) =>
  Array.from(el.querySelectorAll("button")).find((b) => b.textContent === label || b.getAttribute("aria-label") === label);
const names = (el: HTMLElement) =>
  Array.from(el.querySelectorAll('[role="treeitem"] .etree-name')).map((n) => n.textContent);

describe("FactViewer toolbar", () => {
  it("offers remember and consolidation from the + menu", async () => {
    const onRunConsolidation = vi.fn();
    const { data } = layer();
    const el = await mount(data, { scopeId: "alice", onRunConsolidation });
    await until(() => names(el).length === 2, "the facts");

    await click(button(el, "Add"));
    const items = Array.from(el.querySelectorAll('[role="menuitem"]')).map((n) => n.textContent);
    expect(items).toEqual(["remember a fact…", "run consolidation…"]);
    await click(button(el, "run consolidation…"));
    expect(onRunConsolidation).toHaveBeenCalledWith("alice");
    expect(el.querySelector('[role="menu"]')).toBeNull();

    // The remember box is not on the page until asked for.
    expect(el.querySelector(".fact-remember")).toBeNull();
    await click(button(el, "Add"));
    await click(button(el, "remember a fact…"));
    expect(el.querySelector(".fact-remember input")).not.toBeNull();
    await click(button(el, "Close remember a fact"));
    expect(el.querySelector(".fact-remember")).toBeNull();
  });

  it("leaves consolidation out when the host has none", async () => {
    const { data } = layer();
    const el = await mount(data);
    await until(() => names(el).length === 2, "the facts");
    await click(button(el, "Add"));
    const items = Array.from(el.querySelectorAll('[role="menuitem"]')).map((n) => n.textContent);
    expect(items).toEqual(["remember a fact…"]);
  });

  it("sends the class and include toggles to the list", async () => {
    const { data, listFacts } = layer();
    const el = await mount(data);
    await until(() => names(el).length === 2, "the facts");
    await click(button(el, "derived"));
    await click(button(el, "Include refused facts"));
    await until(
      () => listFacts.mock.calls.some((c) => {
        const o = (c as unknown[])[1] as { class?: string; includeRefuted?: boolean };
        return o.class === "derived" && o.includeRefuted === true;
      }),
      "the filtered list",
    );
    expect(button(el, "derived")?.getAttribute("aria-pressed")).toBe("true");
    expect(button(el, "Include refused facts")?.getAttribute("aria-pressed")).toBe("true");
  });
});

describe("FactViewer detail", () => {
  it("shows the selected fact under a header naming it", async () => {
    const { data, getChunk } = layer();
    const el = await mount(data, { scopeId: "alice" });
    await until(() => names(el).length === 2, "the facts");
    // The retired fact's row carries its badge.
    const bob = Array.from(el.querySelectorAll<HTMLElement>('[role="treeitem"]'))[1];
    expect(bob.querySelector(".fact-retired-badge")).not.toBeNull();

    const ada = el.querySelector<HTMLElement>('[role="treeitem"] .etree-row');
    await click(ada);
    expect(getChunk).toHaveBeenCalledWith("user", "f1", { scopeId: "alice" });
    const crumbs = Array.from(el.querySelectorAll(".mv-crumbs li")).map((n) => n.textContent);
    expect(crumbs).toEqual(["user", "alice", "facts", "Ada runs the platform team"]);
    await until(() => (el.textContent ?? "").includes("body of f1"), "the body");
    expect(el.querySelector(".mv-meta-grid")).not.toBeNull();
    expect(el.querySelector('[role="treeitem"]')?.getAttribute("aria-selected")).toBe("true");
  });
});
