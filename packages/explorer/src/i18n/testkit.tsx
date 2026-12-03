// Helpers for the i18n tests (src/i18n*.test.tsx): render with a stub data
// layer, wait for it, click, and the pseudo-locale props. Not part of the
// published build (tsconfig.lib.json excludes it). A test file that uses it
// starts with `// @vitest-environment happy-dom`. An area's own fixtures
// (statements, history, classification) live in that area's test file.
import { act, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, vi } from "vitest";
import { pseudoBundle } from "@loomcycle/i18n";
import type { ExplorerLocale } from "../components/ExplorerRoot";
import type { ExplorerDataLayer } from "../lib/dataLayer";
import type { ChunkRow, PathEntry } from "../types";
import { NAMESPACE, en } from "./en";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let root: Root | undefined;
let host: HTMLElement | undefined;
afterEach(() => {
  act(() => root?.unmount());
  host?.remove();
  root = undefined;
  host = undefined;
});

/** Renders `node` and lets the data layer's promises settle. */
export async function render(node: ReactNode): Promise<HTMLElement> {
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  await act(async () => {
    root!.render(node);
  });
  await settle();
  return host;
}

/** Lets pending promises (the data layer's) and the renders they cause finish. */
export async function settle(): Promise<void> {
  for (let i = 0; i < 5; i++) {
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
  }
}

export async function click(el: Element | null | undefined): Promise<void> {
  if (!el) throw new Error("click: no element");
  await act(async () => {
    (el as HTMLElement).click();
  });
  await settle();
}

/** The first element of `selector` whose text is `text`. */
export function byText(root: Element, selector: string, text: string): Element | undefined {
  return [...root.querySelectorAll(selector)].find((e) => e.textContent?.trim() === text);
}

// ---- A fixed tree: /kb (annotated) with two documents, /notes with one.
const dir = (full_path: string): PathEntry => ({
  name: full_path.slice(full_path.lastIndexOf("/") + 1),
  kind: "directory",
  full_path,
});
const doc = (full_path: string, id: string): PathEntry => ({
  ...dir(full_path),
  kind: "document",
  resource_ref: { document_id: id },
});
const listings: Record<string, PathEntry[]> = {
  "/": [dir("/kb"), dir("/notes")],
  "/kb": [doc("/kb/_annotation", "ann"), dir("/kb/docs")],
  "/kb/docs": [doc("/kb/docs/architecture", "arch"), doc("/kb/docs/plan", "plan")],
  "/notes": [doc("/notes/archive", "archive")],
};
const summaries = [
  { document_id: "ann", title: "kb", type: "Annotation", color_enabled: false, brief: "The knowledge base." },
  { document_id: "arch", title: "Architecture", type: "DesignNote", status: "done", color_enabled: false },
  { document_id: "plan", title: "Plan", type: "Plan", status: "draft", color_enabled: false },
  { document_id: "archive", title: "Archive", type: "Plan", status: "done", color_enabled: false },
];
export const ROOT_CHUNK = "r".repeat(32);
const chunks: ChunkRow[] = [
  { id: ROOT_CHUNK, document_id: "arch", position: 0, title: "Architecture", revision: 1 },
  { id: "s".repeat(32), document_id: "arch", parent_id: ROOT_CHUNK, position: 0, title: "Overview", revision: 1 },
];

/** A data layer answering for the fixed tree; an area's test overrides or adds
 *  methods with `{ ...stubDataLayer(), documentGetEdges: … }`. A method the
 *  stub lacks rejects, so a panel that needs it shows its error state. */
export function stubDataLayer(): ExplorerDataLayer {
  const known = {
    pathLs: vi.fn((path: string) => Promise.resolve({ path, entries: listings[path] ?? [] })),
    documentsSummary: vi.fn((opts: { documentIds?: string[] }) =>
      Promise.resolve({ documents: summaries.filter((s) => opts.documentIds?.includes(s.document_id)) }),
    ),
    documentQueryChunks: vi.fn(() => Promise.resolve({ chunks: [...chunks] })),
    documentGet: vi.fn().mockResolvedValue({ document_id: "arch", title: "Architecture", color_enabled: false }),
    documentGetChunk: vi.fn((id: string) =>
      Promise.resolve({ ...(chunks.find((c) => c.id === id) ?? chunks[0]), body: "Text." }),
    ),
    documentGetEdges: vi.fn().mockResolvedValue({ edges: [] }),
  };
  return new Proxy(known, {
    get: (t, k) => (k in t ? t[k as keyof typeof t] : () => Promise.reject(new Error("not in this test"))),
  }) as unknown as ExplorerDataLayer;
}

/** Text the fixture itself supplies, which no catalog translates. */
export const FIXTURE_TEXT: ReadonlyArray<string | RegExp> = [
  "kb", "docs", "notes", "architecture", "plan", "archive", "_annotation", "Architecture", "Plan", "Archive",
  "Overview", "Text.", "The knowledge base.", "DesignNote", "Annotation", "done", "draft",
];

/** A root in the pseudo-locale: every string it shows from its catalog is
 *  accented, so plain English left in the DOM is text that skipped the catalog. */
export function pseudoProps(): ExplorerLocale {
  return { locale: "en-XA", catalogs: [pseudoBundle(NAMESPACE, en)] };
}
