// @vitest-environment happy-dom
// The board in the pseudo-locale: the root banner, the toolbar, the saved-view
// rail, each layout, the star-map handoff and the view editor. Text left in
// plain English skipped the catalog. Plus the root's lang and a Ukrainian smoke.
import { act, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, describe, expect, it, vi } from "vitest";
import { pseudoBundle } from "@loomcycle/i18n";
import { findUntranslatedText } from "@loomcycle/i18n/testing";
import Loomboard from "./Loomboard";
import type { LoomboardLocale } from "./components/LoomboardRoot";
import type { LoomboardDataLayer } from "./lib/dataLayer";
import type { ChunkDetail, DocRow, LayoutKind } from "./types";
import { NAMESPACE, en } from "./i18n/en";
import uk from "./locales/uk";
import { formatWhen } from "./lib/view";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let root: Root | undefined;
let host: HTMLElement | undefined;
afterEach(() => {
  act(() => root?.unmount());
  host?.remove();
  root = undefined;
  host = undefined;
});

async function settle() {
  for (let i = 0; i < 5; i++) {
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
  }
}

async function render(node: ReactNode): Promise<HTMLElement> {
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  await act(async () => root!.render(node));
  await settle();
  return host;
}

async function click(el: Element | null | undefined) {
  if (!el) throw new Error("click: no element");
  await act(async () => (el as HTMLElement).click());
  await settle();
}

function byText(r: Element, selector: string, text: string): Element | undefined {
  return [...r.querySelectorAll(selector)].find((e) => e.textContent?.trim() === text);
}

// One saved view per layout, plus an untitled one.
const VIEWS: Array<{ id: string; title: string; kind: LayoutKind }> = [
  { id: "v-table", title: "Plans", kind: "table" },
  { id: "v-cards", title: "Cards board", kind: "cards" },
  { id: "v-kanban", title: "Kanban board", kind: "kanban" },
  { id: "v-list", title: "List board", kind: "list" },
  { id: "v-universe", title: "Stars", kind: "universe" },
  { id: "v-untitled", title: "", kind: "table" },
];

function stubData(): LoomboardDataLayer {
  const docs: DocRow[] = VIEWS.map((v) => ({ document_id: v.id, title: v.title, root_chunk_id: `root-${v.id}` }));
  const getChunk = (_: unknown, id: string): Promise<ChunkDetail> => {
    const v = VIEWS.find((x) => `root-${x.id}` === id)!;
    return Promise.resolve({
      id,
      document_id: v.id,
      title: v.title,
      body: "",
      revision: 1,
      position: 0,
      fields: { query: { source: "documents" }, layout: { kind: v.kind } },
    });
  };
  return {
    listViews: vi.fn().mockResolvedValue({ documents: docs }),
    getChunk: vi.fn(getChunk),
    queryDocuments: vi.fn().mockResolvedValue({
      documents: [
        { document_id: "d1", title: "Alpha", root_chunk_id: "r1", type: "Plan", status: "draft", updated_at: 1.7e18 },
        { document_id: "d2", title: "Beta", root_chunk_id: "r2" },
      ],
    }),
    queryChunks: vi.fn().mockResolvedValue({ chunks: [] }),
    listTypes: vi.fn().mockResolvedValue({ types: [] }),
    saveView: vi.fn(),
    updateView: vi.fn(),
    deleteView: vi.fn(),
  } as unknown as LoomboardDataLayer;
}

// Data the fixture supplies: view and row titles, types, statuses.
const ALLOW: ReadonlyArray<string | RegExp> = [
  "Plans", "Cards board", "Kanban board", "List board", "Stars", "Alpha", "Beta", "Plan", "draft",
  // The editor's path example is a path, and its document-id placeholder a field key.
  "/loomcycle/rfcs", "document_id",
];

function pseudo(): LoomboardLocale {
  return { locale: "en-XA", catalogs: [pseudoBundle(NAMESPACE, en)] };
}

function untranslated(r: Element = document.body): string[] {
  return findUntranslatedText(r, { allow: ALLOW });
}

describe("loomboard i18n", () => {
  it("TestLoomboard_RootCarriesLangOnlyWhenGivenALocale", async () => {
    let r = await render(<Loomboard dataLayer={stubData()} locale="uk" catalogs={[uk]} />);
    expect(r.querySelector(".loomcycle-loomboard")!.getAttribute("lang")).toBe("uk");
    act(() => root?.unmount());
    r = await render(<Loomboard dataLayer={stubData()} />);
    expect(r.querySelector(".loomcycle-loomboard")!.hasAttribute("lang")).toBe(false);
  });

  it("TestLoomboard_NoSourceBannerIsTranslated", async () => {
    const r = await render(<Loomboard {...pseudo()} />);
    expect(r.querySelector(".error-banner")).not.toBeNull();
    expect(untranslated(r)).toEqual([]);
  });

  it("TestLoomboard_RailToolbarAndEveryLayoutAreTranslated", async () => {
    const r = await render(<Loomboard dataLayer={stubData()} {...pseudo()} />);
    // The rail, the scope toggle and the empty main pane.
    expect(r.querySelectorAll(".view-item").length).toBe(VIEWS.length);
    expect(untranslated(r)).toEqual([]);
    // A new view's editor, with no view open.
    await click(r.querySelector(".view-new"));
    expect(r.querySelector(".view-editor-head")).not.toBeNull();
    expect(untranslated(r)).toEqual([]);
    for (const v of VIEWS.filter((x) => x.title)) {
      await click(byText(r, ".view-item", v.title));
      expect(r.querySelector(".board-view")).not.toBeNull();
      expect(untranslated(r), v.kind).toEqual([]);
    }
  });

  it("TestLoomboard_EmptyBoardAndEditorAreTranslated", async () => {
    const data = stubData();
    (data.queryDocuments as ReturnType<typeof vi.fn>).mockResolvedValue({ documents: [] });
    const r = await render(<Loomboard dataLayer={data} {...pseudo()} />);
    await click(byText(r, ".view-item", "Plans"));
    expect(r.querySelector(".board-empty")).not.toBeNull();
    expect(untranslated(r)).toEqual([]);
    // Edit the open view, switched to the chunks source and kanban.
    await click(r.querySelector(".loomboard-actions .btn-ghost"));
    expect(r.querySelector(".view-editor")).not.toBeNull();
    expect(untranslated(r)).toEqual([]);
    const selects = r.querySelectorAll<HTMLSelectElement>(".view-editor select");
    await act(async () => {
      for (const [sel, v] of [[selects[0], "chunks"], [selects[1], "kanban"]] as const) {
        sel.value = v;
        sel.dispatchEvent(new Event("change", { bubbles: true }));
      }
    });
    await settle();
    // Save without a title: the validation message.
    const title = r.querySelector<HTMLInputElement>(".view-editor input")!;
    await act(async () => {
      Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(title, "");
      title.dispatchEvent(new Event("input", { bubbles: true }));
    });
    await act(async () => {
      r.querySelector("form")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    });
    await settle();
    expect(r.querySelector(".view-editor-error")).not.toBeNull();
    expect(r.querySelectorAll(".view-editor .field").length).toBeGreaterThan(7);
    expect(untranslated(r)).toEqual([]);
  });

  it("TestLoomboard_RendersInUkrainian", async () => {
    const r = await render(<Loomboard dataLayer={stubData()} locale="uk" catalogs={[uk]} />);
    expect(r.querySelector(".view-list-title")!.textContent).toBe("Подання");
    expect(r.querySelector(".view-new")!.getAttribute("title")).toBe("Нове подання");
    await click(byText(r, ".view-item", "Plans"));
    expect([...r.querySelectorAll("th")].map((th) => th.textContent)).toEqual(["Назва", "Тип", "Статус", "Оновлено"]);
  });

  it("TestFormatWhen_UsesTheGivenFormatterAndKeepsTheDefault", () => {
    const ns = Date.UTC(2026, 0, 2) * 1e6;
    expect(formatWhen(ns, (ms) => `at ${ms}`)).toBe(`at ${Date.UTC(2026, 0, 2)}`);
    expect(formatWhen(ns)).toBe(new Date(Date.UTC(2026, 0, 2)).toLocaleDateString());
    expect(formatWhen(undefined, () => "x")).toBe("");
  });
});
