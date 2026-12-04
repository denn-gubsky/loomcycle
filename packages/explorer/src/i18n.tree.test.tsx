// @vitest-environment happy-dom
// The Path tree console in the pseudo-locale: the toolbar, the tree and its
// rows, search and filter, the create menu and dialogs, the detail pane, the
// delete and copy / move dialogs, the trail, the breadcrumb and the panes. Text
// left in plain English skipped the catalog. The document viewer beside the
// tree is the viewer area's (src/i18n.viewer.test.tsx) and is not checked here.
import { act } from "react";
import { describe, expect, it, vi } from "vitest";
import { findUntranslatedText } from "@loomcycle/i18n/testing";
import PathExplorer from "./PathExplorer";
import PathTree from "./components/PathTree";
import DocTrail from "./components/DocTrail";
import Breadcrumb from "./components/Breadcrumb";
import { CollapseButton, PaneRail } from "./components/Pane";
import { TreeMarks } from "./components/TreeRow";
import { ExplorerRoot } from "./components/ExplorerRoot";
import uk from "./locales/uk";
import { tree as ukTree } from "./i18n/uk/tree";
import { FIXTURE_TEXT, byText, click, pseudoProps, render, settle, stubDataLayer } from "./i18n/testkit";
import type { ExplorerDataLayer } from "./lib/dataLayer";
import type { TransferResult } from "./lib/transfer";
import type { DirListing } from "./lib/lazyPathTree";

// Text this file's fixtures supply: paths, ids, codes, errors and labels a
// caller passes in.
const ALLOW: ReadonlyArray<string | RegExp> = [
  ...FIXTURE_TEXT,
  /\/kb[\w/]*/,
  "listing refused",
  "chunk outline",
  "chunks",
  "First doc",
  "Second doc",
  "Third doc",
  "Fourth doc",
  "Fifth doc",
  "verify_failed",
  "exists",
  "dz",
  "dw",
];

function transferAnswer(over: Partial<TransferResult> = {}): TransferResult {
  return {
    dry_run: true,
    documents: [],
    counts: { documents: 2, chunks: 9, revisions: 4, statements: 1, assets: 0 },
    refused: [{ document_id: "dx", code: "id_collision", detail: "taken" }],
    refused_count: 1,
    dangling: [{ statement_id: "e1", kind: "cites", from: "c1", to: "c9", outside: "to" }],
    dangling_count: 1,
    to_finish: ["dy"],
    unfinished: [{ document_id: "dz", code: "verify_failed" }],
    name_failures: [{ document_id: "dw", path: "/kb/x", error: "exists" }],
    body_failures: 1,
    statements_failed: 2,
    ...over,
  };
}

// The stub data layer plus what the console's detail pane and dialogs ask.
function consoleData(): ExplorerDataLayer {
  const stub = stubDataLayer();
  const mine: Record<string, unknown> = {
    pathIsStored: vi.fn().mockResolvedValue(false),
    documentsTransfer: vi.fn((req: { op: string }) =>
      Promise.resolve(transferAnswer(req.op === "move" ? { blocked_by: "dangling_relations" } : {})),
    ),
  };
  return new Proxy(stub, {
    get: (t, k) => (typeof k === "string" && k in mine ? mine[k] : t[k as keyof typeof t]),
    has: (t, k) => (typeof k === "string" && k in mine) || k in t,
  }) as ExplorerDataLayer;
}

function untranslated(root: Element = document.body): string[] {
  return findUntranslatedText(root, { allow: ALLOW });
}

async function typeInto(input: HTMLInputElement, v: string) {
  await act(async () => {
    const set = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!;
    set.call(input, v);
    input.dispatchEvent(new Event("input", { bubbles: true }));
  });
  await settle();
}

async function clickRow(el: Element, name: string) {
  await click(byText(el, ".etree-name", name)?.closest(".etree-row"));
}

async function openRow(el: Element, name: string) {
  await click(byText(el, ".etree-name", name)?.closest(".etree-row")?.querySelector(".etree-caret"));
}

// The console's own parts: everything but the document viewer.
function consoleParts(el: Element): Element[] {
  return [...el.querySelectorAll(".paths-console > .paths-view > .splitter-left, .paths-detail, .empty, .modal-overlay, .doc-crumbs")];
}

function untranslatedIn(parts: Element[]): string[] {
  return parts.flatMap((p) => untranslated(p));
}

describe("the Path tree console in the pseudo-locale", () => {
  it("TestTreeI18n_ToolbarTreeAndDetailPaneAreTranslated", async () => {
    const el = await render(
      <PathExplorer dataLayer={consoleData()} defaultScope="tenant" renderNavigator={() => null} {...pseudoProps()} />,
    );
    expect(el.querySelector(".etree-name")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);

    // A folder: its card, scope, the stored row and the actions.
    await clickRow(el, "kb");
    expect(el.querySelector(".paths-detail")).not.toBeNull();
    expect(el.querySelector(".paths-detail dd")?.textContent).not.toBe("");
    expect(untranslated(el)).toEqual([]);
  });

  it("TestTreeI18n_SearchAndFilterLinesAreTranslated", async () => {
    const el = await render(<PathExplorer dataLayer={consoleData()} defaultScope="tenant" {...pseudoProps()} />);
    await clickRow(el, "kb");
    await click(el.querySelector(".paths-find-toggle"));
    const input = el.querySelector<HTMLInputElement>(".paths-find-input")!;
    expect(untranslated(el.querySelector(".paths-find")!)).toEqual([]);
    await typeInto(input, "docs");
    expect(el.querySelector(".paths-find-count")).not.toBeNull();
    expect(untranslated(el.querySelector(".paths-find")!)).toEqual([]);
    await typeInto(input, "zzz");
    expect(untranslated(el.querySelector(".paths-find")!)).toEqual([]);
    // The filter mode and its fields.
    await click([...el.querySelectorAll(".paths-find-mode button")][1]);
    expect(el.querySelectorAll(".paths-find-field").length).toBe(2);
    expect(untranslated(el.querySelector(".paths-find")!)).toEqual([]);
  });

  it("TestTreeI18n_CreateMenuAndDialogsAreTranslated", async () => {
    const el = await render(<PathExplorer dataLayer={consoleData()} defaultScope="tenant" {...pseudoProps()} />);
    await click(el.querySelector(".paths-create-menu > button"));
    expect(el.querySelector(".paths-create-list")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
    // New folder: a bad name shows the dialog's own refusal.
    await click(el.querySelectorAll(".paths-create-list button")[0]);
    expect(el.querySelector(".modal")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
    await typeInto(el.querySelector<HTMLInputElement>(".path-modal-input")!, "bad name");
    await act(async () => {
      el.querySelector<HTMLFormElement>(".modal")!.requestSubmit();
    });
    await settle();
    expect(el.querySelector(".modal-err")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
    await click(el.querySelector(".modal-buttons button"));
    // New document.
    await click(el.querySelector(".paths-create-menu > button"));
    await click(el.querySelectorAll(".paths-create-list button")[1]);
    expect(el.querySelectorAll(".path-field").length).toBe(2);
    expect(untranslated(el)).toEqual([]);
  });

  it("TestTreeI18n_RenameDeleteAndTransferDialogsAreTranslated", async () => {
    const el = await render(<PathExplorer dataLayer={consoleData()} defaultScope="tenant" {...pseudoProps()} />);
    await clickRow(el, "kb");
    const actions = () => [...el.querySelectorAll(".paths-detail-actions button")];
    // Rename / move, with a bad path.
    await click(actions()[0]);
    await typeInto(el.querySelector<HTMLInputElement>(".path-modal-input")!, "kb2");
    await act(async () => {
      el.querySelector<HTMLFormElement>(".modal")!.requestSubmit();
    });
    await settle();
    expect(el.querySelector(".modal-err")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
    await click(el.querySelector(".modal-buttons button"));
    // Delete the branch: it lists the folder and counts its documents.
    await click(el.querySelector(".paths-detail-actions .danger"));
    expect(el.querySelector(".modal-context")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
    await click(el.querySelector(".modal-buttons button"));
    // Copy / move to another scope: the dry run, then the move's blocked one.
    await click(actions()[1]);
    expect(el.querySelector(".modal select")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
    await act(async () => {
      el.querySelector<HTMLFormElement>(".modal")!.requestSubmit();
    });
    await settle();
    expect(el.querySelectorAll(".modal [aria-live] div").length).toBeGreaterThan(5);
    expect(untranslated(el)).toEqual([]);
    await click([...el.querySelectorAll(".modal .paths-nav-switch button")][1]);
    await act(async () => {
      el.querySelector<HTMLFormElement>(".modal")!.requestSubmit();
    });
    await settle();
    expect(el.querySelector(".modal input[type=checkbox]")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
    // A move into the same scope is refused before it is sent.
    await act(async () => {
      const select = el.querySelector<HTMLSelectElement>(".modal select")!;
      select.value = "tenant";
      select.dispatchEvent(new Event("change", { bubbles: true }));
    });
    await settle();
    expect(el.querySelector(".modal-err")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
  });

  it("TestTreeI18n_DocumentBreadcrumbIsTranslated", async () => {
    const el = await render(<PathExplorer dataLayer={consoleData()} defaultScope="tenant" {...pseudoProps()} />);
    await openRow(el, "kb");
    await openRow(el, "docs");
    await clickRow(el, "architecture");
    expect(el.querySelector(".doc-crumbs")).not.toBeNull();
    expect(untranslatedIn(consoleParts(el))).toEqual([]);
  });

  it("TestTreeI18n_TreeStatesTrailPanesAndMarksAreTranslated", async () => {
    const listing = (over: Partial<DirListing>): DirListing => ({
      entries: [],
      loaded: true,
      loading: false,
      ...over,
    }) as DirListing;
    const base = {
      expanded: new Set(["/kb", "/kb/docs", "/notes"]),
      onToggle: () => {},
      onLoadMore: () => {},
      onRetry: () => {},
      onSelect: () => {},
    };
    const kb = {
      name: "kb",
      fullPath: "/kb",
      kind: "directory",
      documents: 12000,
      documentsCapped: true,
      listing: listing({ error: "listing refused" }),
      children: [],
    };
    const notes = {
      name: "notes",
      fullPath: "/notes",
      kind: "directory",
      documents: 1,
      listing: listing({}),
      children: [],
    };
    const trail = ["First doc", "Second doc", "Third doc", "Fourth doc", "Fifth doc"].map((title, i) => ({
      documentId: `d${i}`,
      title,
    }));
    const el = await render(
      <ExplorerRoot dataLayer={stubDataLayer()} {...pseudoProps()}>
        <PathTree {...base} tree={[kb, notes]} root={listing({ nextCursor: "c", entries: [] })} />
        <PathTree {...base} tree={[kb]} root={listing({ nextCursor: "c" })} filtered />
        <PathTree {...base} tree={[]} root={listing({})} />
        <PathTree {...base} tree={[]} root={listing({})} filtered />
        <PathTree {...base} tree={[]} root={undefined} />
        <PathTree {...base} tree={[notes]} root={listing({ loading: true, nextCursor: "c" })} filtered />
        <DocTrail trail={trail} onJump={() => {}} />
        <Breadcrumb path="/kb/docs/architecture" onFolder={() => {}} />
        <CollapseButton label="chunk outline" side="left" shortcut="{" onClick={() => {}} />
        <PaneRail label="chunk outline" icon="outline" count={3} countLabel="chunks" side="left" shortcut="{" onExpand={() => {}} />
        <TreeMarks type="Plan" status="draft" />
      </ExplorerRoot>,
    );
    expect(el.querySelectorAll(".etree-count[aria-label]").length).toBeGreaterThan(0);
    expect(el.querySelector(".doc-trail-gap")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
  });

  it("TestTreeI18n_NoSourceBannerIsTranslated", async () => {
    const el = await render(<PathExplorer {...pseudoProps()} />);
    expect(el.querySelector(".error-banner")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
  });
});

describe("the Path tree console in Ukrainian", () => {
  it("TestTreeI18n_UkrainianToolbarAndEmptyState", async () => {
    const el = await render(<PathExplorer dataLayer={consoleData()} defaultScope="tenant" locale="uk" catalogs={[uk]} />);
    expect(el.querySelector(".paths-scope button[aria-pressed=true]")?.textContent).toBe(ukTree["scope.tenant"]);
    expect(el.querySelector(".right .empty")?.textContent).toBe(ukTree["data.selectHint"]);
    expect(el.querySelector(".etree")?.getAttribute("aria-label")).toBe("Дерево шляхів");
  });

  it("TestTreeI18n_UkrainianCreateMenuAndCountAgreeWithTheNumber", async () => {
    const el = await render(<PathExplorer dataLayer={consoleData()} defaultScope="tenant" locale="uk" catalogs={[uk]} />);
    await click(el.querySelector(".paths-create-menu > button"));
    expect(el.querySelector(".paths-create-list button")?.textContent).toBe("папка");
    const counts = await render(
      <ExplorerRoot dataLayer={stubDataLayer()} locale="uk" catalogs={[uk]}>
        <PathTree
          tree={[{ name: "kb", fullPath: "/kb", kind: "directory", documents: 3, children: [] }]}
          root={{ entries: [], loaded: true, loading: false } as unknown as DirListing}
          expanded={new Set()}
          onToggle={() => {}}
          onLoadMore={() => {}}
          onRetry={() => {}}
          onSelect={() => {}}
        />
      </ExplorerRoot>,
    );
    expect(counts.querySelector(".etree-count")?.getAttribute("aria-label")).toBe("3 документи");
  });
});
