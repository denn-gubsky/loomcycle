// @vitest-environment happy-dom
import { act } from "react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import PathExplorer from "../PathExplorer";
import type { ExplorerDataLayer } from "../lib/dataLayer";
import { RequestError } from "../lib/createClient";
import { NAVIGATOR_KEY } from "../lib/navigator";
import { UNPLACED, type SchemeTreePage, type SchemeTreeRequest, type TaxonomySchemes } from "../lib/taxonomy";
import { findUntranslatedText } from "@loomcycle/i18n/testing";
import { FIXTURE_TEXT, byText, click, pseudoProps, render, settle, stubDataLayer } from "../i18n/testkit";

// A mocked GET /v1/_ontology/schemes/tree over one scheme, "topics":
//   (unplaced)       archive (no path)
//   Money            6 in all, 2 direct; child Benefits; two pages of documents
//     Benefits       4 in all, a leaf
//   Health           retired leaf
// With include_proposed, Money counts 7.
function schemeTree(req: SchemeTreeRequest): SchemeTreePage {
  const scheme = { name: "topics", chunk_id: "s-topics", members: 10, unplaced: 3 };
  const p = req.includeProposed;
  if (!req.node) {
    return {
      scheme,
      children: [
        { chunk_id: "c-money", tag: "topics/money", name: "Money", members: p ? 7 : 6, direct_members: 2, has_children: true },
        { chunk_id: "c-health", tag: "topics/health", name: "Health", members: 1, direct_members: 1, has_children: false, retired: true },
      ],
      documents: [],
    };
  }
  if (req.node === UNPLACED) {
    return {
      scheme,
      node: { tag: UNPLACED, name: UNPLACED, members: 3, direct_members: 3 },
      children: [],
      documents: [{ document_id: "archive", title: "Archive" }],
    };
  }
  if (req.node === "c-money") {
    const node = { chunk_id: "c-money", tag: "topics/money", name: "Money", members: p ? 7 : 6, direct_members: 2 };
    if (req.after === "p2") {
      return {
        scheme,
        node,
        children: [],
        documents: [
          {
            document_id: "plan",
            title: "Plan",
            type: "Plan",
            path: "/kb/docs/plan",
            placement: { status: "proposed", method: "rule:assign", confidence: 0.8 },
            also: ["topics/health"],
          },
        ],
      };
    }
    return {
      scheme,
      node,
      children: [
        { chunk_id: "c-benefits", tag: "topics/money/benefits", name: "Benefits", members: 4, direct_members: 4, has_children: false },
      ],
      documents: [
        {
          document_id: "arch",
          title: "Architecture",
          type: "DesignNote",
          path: "/kb/docs/architecture",
          brief: "How it is built.",
          placement: { status: "asserted", method: "manual" },
        },
      ],
      next_cursor: "p2",
    };
  }
  if (req.node === "c-benefits") {
    return {
      scheme,
      node: { chunk_id: "c-benefits", tag: "topics/money/benefits", name: "Benefits", members: 4, direct_members: 4 },
      children: [],
      documents: [],
    };
  }
  throw new RequestError("no such concept", 404, "node_not_found");
}

const CONFIRMED: TaxonomySchemes = { confirmed: true, schemes: [{ name: "topics" }, { name: "audience" }] };

function taxonomyData(over: Partial<ExplorerDataLayer> = {}) {
  const tree = vi.fn((req: SchemeTreeRequest) => {
    try {
      return Promise.resolve(schemeTree(req));
    } catch (e) {
      return Promise.reject(e);
    }
  });
  const schemes = vi.fn(() => Promise.resolve(CONFIRMED));
  const base = stubDataLayer();
  const data = new Proxy(base, {
    get: (t, k) => {
      if (k in over) return over[k as keyof ExplorerDataLayer];
      if (k === "ontologySchemes") return schemes;
      if (k === "ontologySchemeTree") return tree;
      return t[k as keyof ExplorerDataLayer];
    },
  });
  return { data, tree, schemes };
}

// The tree row (the treeitem <li>) whose name is `name`.
function item(root: Element, name: string): HTMLElement {
  const nameEl = [...root.querySelectorAll(".paths-taxonomy .etree-name")].find((e) => e.textContent?.trim() === name);
  const li = nameEl?.closest("li");
  if (!li) throw new Error(`no row ${name}`);
  return li as HTMLElement;
}
const rowOf = (root: Element, name: string) => item(root, name).querySelector(":scope > .etree-row");
const caretOf = (root: Element, name: string) => item(root, name).querySelector(":scope > .etree-row > .etree-caret");
const countOf = (root: Element, name: string) =>
  item(root, name).querySelector(":scope > .etree-row > .etree-count")?.textContent;
const nodesAsked = (tree: ReturnType<typeof taxonomyData>["tree"]) => tree.mock.calls.map((c) => c[0].node ?? "");

async function openTaxonomy(data: ExplorerDataLayer) {
  const el = await render(<PathExplorer dataLayer={data} defaultScope="user" taxonomy />);
  await click(byText(el, ".paths-nav-switch button", "taxonomy"));
  return el;
}

beforeEach(() => {
  try {
    globalThis.localStorage?.clear();
  } catch {
    // no storage in this environment
  }
});

describe("taxonomy navigator", () => {
  it("TestTaxonomy_NotOfferedWithoutTheProp", async () => {
    const { data } = taxonomyData();
    const el = await render(<PathExplorer dataLayer={data} defaultScope="tenant" />);
    expect(el.querySelector(".paths-nav-switch")).toBeNull();
  });

  it("TestTaxonomy_SwitchMovesToTheTenantScopeAndShowsTopConceptsWithCounts", async () => {
    const { data, tree } = taxonomyData();
    const el = await openTaxonomy(data);
    expect(byText(el, ".paths-scope button", "tenant")?.getAttribute("aria-pressed")).toBe("true");
    expect((byText(el, ".paths-scope button", "user") as HTMLButtonElement).disabled).toBe(true);
    expect(countOf(el, "Money")).toBe("6");
    expect(countOf(el, "Health")).toBe("1");
    expect(countOf(el, "(unplaced)")).toBe("3");
    expect(item(el, "Health").querySelector(".paths-taxonomy-retired")).not.toBeNull();
    // Only the top level is read until something is opened.
    expect(nodesAsked(tree)).toEqual([""]);
    expect(tree.mock.calls[0][0]).toMatchObject({ scheme: "topics", includeProposed: false });
    // The tree's own create and search controls are not offered here.
    expect(el.querySelector(".paths-find-toggle")).toBeNull();
  });

  it("TestTaxonomy_ExpandReadsOneLevel", async () => {
    const { data, tree } = taxonomyData();
    const el = await openTaxonomy(data);
    expect(el.textContent).not.toContain("Benefits");
    await click(caretOf(el, "Money"));
    expect(nodesAsked(tree)).toEqual(["", "c-money"]);
    expect(countOf(el, "Benefits")).toBe("4");
    // Benefits is a leaf: no caret to open, nothing more read.
    expect((caretOf(el, "Benefits") as HTMLButtonElement).disabled).toBe(true);
  });

  it("TestTaxonomy_SelectListsDirectDocumentsAndLoadsMore", async () => {
    const { data, tree } = taxonomyData();
    const el = await openTaxonomy(data);
    expect(el.textContent).toContain("Pick a concept");
    await click(rowOf(el, "Money"));
    const docs = () => [...el.querySelectorAll(".paths-taxonomy-doc-title")].map((e) => e.textContent);
    expect(docs()).toEqual(["Architecture"]);
    expect(el.querySelector(".paths-taxonomy-docs-counts")?.textContent).toBe("2 placed here · 6 in all");
    expect(el.querySelector(".paths-taxonomy-doc-path")?.textContent).toBe("/kb/docs/architecture");
    expect(el.textContent).toContain("How it is built.");
    expect(el.querySelector(".paths-taxonomy-doc-proposed")).toBeNull();

    await click(byText(el, ".paths-taxonomy-docs .paths-taxonomy-more", "Load more (1 shown)"));
    expect(tree.mock.calls.at(-1)![0]).toMatchObject({ node: "c-money", after: "p2" });
    expect(docs()).toEqual(["Architecture", "Plan"]);
    const proposed = el.querySelector(".paths-taxonomy-doc.proposed .paths-taxonomy-doc-proposed");
    expect(proposed?.textContent).toBe("proposed");
    expect(proposed?.getAttribute("title")).toBe("Proposed by rule:assign with 80% confidence, not yet accepted");
    expect(el.querySelector(".paths-taxonomy-doc-also")?.textContent).toBe("also in topics/health");
    expect(el.querySelector(".paths-taxonomy-docs .paths-taxonomy-more")).toBeNull();
  });

  it("TestTaxonomy_UnplacedListsDocumentsUnderNoConcept", async () => {
    const { data, tree } = taxonomyData();
    const el = await openTaxonomy(data);
    await click(rowOf(el, "(unplaced)"));
    expect(tree.mock.calls.at(-1)![0].node).toBe(UNPLACED);
    expect([...el.querySelectorAll(".paths-taxonomy-doc-title")].map((e) => e.textContent)).toEqual(["Archive"]);
  });

  it("TestTaxonomy_EmptyConceptSaysSo", async () => {
    const { data } = taxonomyData();
    const el = await openTaxonomy(data);
    await click(caretOf(el, "Money"));
    await click(rowOf(el, "Benefits"));
    expect(el.textContent).toContain("No document is placed directly on this concept.");
  });

  it("TestTaxonomy_ShowProposedReadsAgainWithIncludeProposed", async () => {
    const { data, tree } = taxonomyData();
    const el = await openTaxonomy(data);
    await click(caretOf(el, "Money"));
    const box = el.querySelector<HTMLInputElement>(".paths-taxonomy-proposed input")!;
    await click(box);
    expect(countOf(el, "Money")).toBe("7");
    const proposedCalls = tree.mock.calls.filter((c) => c[0].includeProposed).map((c) => c[0].node ?? "");
    // The open concept is read again too, so it stays open.
    expect(proposedCalls.sort()).toEqual(["", "c-money"]);
    expect(el.textContent).toContain("Benefits");
  });

  it("TestTaxonomy_OpeningADocumentShowsItInTheViewer", async () => {
    const { data } = taxonomyData();
    const el = await openTaxonomy(data);
    await click(rowOf(el, "Money"));
    await click(el.querySelector(".paths-taxonomy-doc"));
    await settle();
    expect(data.documentQueryChunks).toHaveBeenCalledWith("arch", "tenant", undefined);
    expect(el.querySelector(".paths-doc")).not.toBeNull();
    expect(el.querySelector(".paths-taxonomy-doc")?.getAttribute("aria-current")).toBe("true");
    // The taxonomy stays on screen beside the document.
    expect(el.querySelector(".paths-taxonomy")).not.toBeNull();
  });

  it("TestTaxonomy_SchemePickerReadsTheChosenScheme", async () => {
    const { data, tree } = taxonomyData();
    const el = await openTaxonomy(data);
    const select = el.querySelector<HTMLSelectElement>(".paths-taxonomy-scheme")!;
    expect([...select.options].map((o) => o.value)).toEqual(["topics", "audience"]);
    await act(async () => {
      select.value = "audience";
      select.dispatchEvent(new Event("change", { bubbles: true }));
    });
    await settle();
    expect(tree.mock.calls.at(-1)![0]).toMatchObject({ scheme: "audience" });
  });

  it("TestTaxonomy_PersistedChoiceOpensOnTheTenantScope", async () => {
    let stored = false;
    try {
      globalThis.localStorage.setItem(NAVIGATOR_KEY, "taxonomy");
      stored = true;
    } catch {
      // no storage: nothing is remembered, nothing to check
    }
    if (!stored) return;
    const { data } = taxonomyData();
    const el = await render(<PathExplorer dataLayer={data} defaultScope="user" taxonomy />);
    expect(el.querySelector(".paths-taxonomy")).not.toBeNull();
    // The first listing is already the tenant's: no user-scope read to throw away.
    expect(vi.mocked(data.pathLs).mock.calls.map((c) => c[1])).toEqual(["tenant"]);
  });
});

describe("taxonomy navigator in the pseudo-locale", () => {
  it("TestTaxonomyI18n_NavigatorTextIsTranslated", async () => {
    const { data } = taxonomyData();
    const el = await render(<PathExplorer dataLayer={data} defaultScope="tenant" taxonomy {...pseudoProps()} />);
    await click(el.querySelector(".paths-nav-switch button:last-child"));
    await click(caretOf(el, "Money"));
    await click(rowOf(el, "Money"));
    await click(el.querySelector(".paths-taxonomy-docs .paths-taxonomy-more"));
    expect(el.querySelector(".paths-taxonomy-doc-proposed")).not.toBeNull();
    // Applied in order: the tags and paths go first, before "topics" or "plan"
    // would cut them into pieces.
    const allow: ReadonlyArray<string | RegExp> = [
      /\/kb\/docs\/\w+/, /topics\/[\w/]+/,
      ...FIXTURE_TEXT,
      "Money", "Health", "Benefits", "topics", "audience", "How it is built.", "rule:assign",
    ];
    expect(findUntranslatedText(el.querySelector(".paths-console .splitter-left")!, { allow })).toEqual([]);
  });
});

describe("taxonomy navigator states", () => {
  it("TestTaxonomy_UnconfirmedOntologyShowsNothingToBrowse", async () => {
    const { data, tree } = taxonomyData({
      ontologySchemes: vi.fn(() => Promise.resolve({ confirmed: false, schemes: [] })),
    });
    const el = await openTaxonomy(data);
    expect(el.textContent).toContain("The tenant ontology is not confirmed");
    expect(tree).not.toHaveBeenCalled();
  });

  it("TestTaxonomy_NoSchemesSaysSo", async () => {
    const { data } = taxonomyData({
      ontologySchemes: vi.fn(() => Promise.resolve({ confirmed: true, schemes: [] })),
    });
    const el = await openTaxonomy(data);
    expect(el.textContent).toContain("The tenant ontology declares no concept schemes.");
  });

  it("TestTaxonomy_ForbiddenOntologyReadSaysSo", async () => {
    const { data } = taxonomyData({
      ontologySchemes: vi.fn(() => Promise.reject(new RequestError("forbidden", 403, "forbidden"))),
    });
    const el = await openTaxonomy(data);
    expect(el.querySelector(".paths-taxonomy-err")?.textContent).toBe("You may not read this tenant's ontology.");
  });

  it("TestTaxonomy_UnavailableTreeOffersARetry", async () => {
    let fail = true;
    const { data: base } = taxonomyData();
    const tree = vi.fn((req: SchemeTreeRequest) =>
      fail
        ? Promise.reject(new RequestError("down", 503, "ontology_unavailable"))
        : Promise.resolve(schemeTree(req)),
    );
    const data = new Proxy(base, {
      get: (t, k) => (k === "ontologySchemeTree" ? tree : t[k as keyof ExplorerDataLayer]),
    });
    const el = await openTaxonomy(data);
    expect(el.querySelector(".paths-taxonomy-err")?.textContent).toContain("The ontology cannot be read right now.");
    fail = false;
    await click(el.querySelector(".paths-taxonomy-retry"));
    expect(countOf(el, "Money")).toBe("6");
  });

  it("TestTaxonomy_VanishedConceptSaysSo", async () => {
    const { data } = taxonomyData();
    const el = await openTaxonomy(data);
    await click(rowOf(el, "Health")); // the mock knows no c-health node
    expect(el.querySelector(".paths-taxonomy-docs .paths-taxonomy-err")?.textContent).toContain(
      "This concept is no longer in the scheme.",
    );
  });
});
