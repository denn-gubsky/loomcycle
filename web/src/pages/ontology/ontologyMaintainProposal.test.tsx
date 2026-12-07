// @vitest-environment happy-dom
import { act, type ReactNode } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter, Outlet, Route, Routes } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { LoomcycleI18nProvider, pseudoBundle, PSEUDO_LOCALE } from "@loomcycle/i18n";
import { findUntranslatedText } from "@loomcycle/i18n/testing";
import { NAMESPACE, en } from "../../i18n/en";
import type { OntologyResponse, OntologySignals, Principal } from "../../api";
import OntologySection from "../OntologyPage";

// The maintain signals on the Health tab and the proposals kb/ontologist files from them
// (RFC GQ P7.13): the tab reads GET /v1/_ontology?signals=all only when asked and shows
// one card per signal; a change proposal shows its signal, its quotes, the fields it adds
// or the class it merges into; an instance add names recurring_subject.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const operator = { tenant_id: "t", subject: "ops", scopes: ["substrate:tenant"], is_admin: false, legacy: false } as Principal;

const baseSignals: OntologySignals = {
  ontology: { document_id: "doc-onto", confirmed: true, fingerprint: "f0" },
  complete: true,
  scopes_counted: 1,
  scopes_skipped: 0,
  undeclared_types: [],
  undeclared_kinds: [],
  invalid_ends: [],
  truncated: [],
  private: { types: 0, type_rows: 0, kinds: 0, kind_statements: 0, ends: 0 },
};

const maintain: OntologySignals = {
  ...baseSignals,
  recurring_subjects: {
    subjects: [{ document_id: "doc-acme", root_chunk_id: "r-acme", class: "Memo", documents: 4, statements: 9 }],
    truncated: false,
  },
  undeclared_fields: {
    complete: true,
    classes_scanned: 2,
    classes: [
      { chunk_id: "c-memo", class: "Memo", rows: 40, sampled: 40, fields: [{ name: "due", type: "date", chunks: 12, documents: 5 }] },
    ],
    truncated: false,
  },
  near_duplicates: {
    complete: true,
    classes: [
      {
        retire: { chunk_id: "c-note", class: "Note", rows: 3, dependents: 2 },
        merge_into: { chunk_id: "c-memo", class: "Memo", rows: 40, dependents: 17 },
        match: "alt",
        field_overlap: 0.75,
        identity_collisions: 1,
      },
    ],
    relations: [{ a: "r-cites", b: "r-refs", match: "name" }],
    instances: [],
    truncated: false,
  },
  unused_entries: { complete: false, checked: 6, entries: [], truncated: false },
};

const state: OntologyResponse = {
  tenant: "t",
  path: "/memory/ontology",
  document_id: "doc-onto",
  status: "confirmed",
  confirmed: true,
  provisioned: true,
  sections: ["classes", "relations", "instances"],
  terms: [
    { name: "Memo", source: "tenant" },
    { name: "Note", source: "tenant" },
  ],
  effective: [],
  class_chunks: { Memo: "c-memo", Note: "c-note" },
  relations: [{ name: "cites", source: "tenant", chunk_id: "r-cites" }],
  proposals: [
    {
      chunk_id: "p-due",
      name: "Memo",
      status: "proposed",
      change: {
        op: "edit",
        target: "c-memo",
        target_name: "Memo",
        section: "classes",
        kind: "class",
        add_fields: [{ name: "due", type: "date" }],
        signal: "undeclared_field",
        evidence: [{ chunk_id: "k-due", quote: "due 2026-12-01" }],
        filed_by: { agent: "kb/ontologist", run_id: "run-9" },
      },
    },
    {
      chunk_id: "p-note",
      name: "Note",
      status: "proposed",
      change: {
        op: "retire",
        target: "c-note",
        target_name: "Note",
        section: "classes",
        kind: "class",
        merge_into: "c-memo",
        merge_into_name: "Memo",
        signal: "near_duplicate",
      },
    },
    {
      chunk_id: "p-acme",
      name: "Acme",
      status: "proposed",
      section: "instances",
      entry: {
        kind: "instance",
        signal: "recurring_subject",
        evidence: [{ chunk_id: "k-acme", quote: "Acme signed" }],
        filed_by: { agent: "kb/ontologist", run_id: "run-9" },
      },
    },
  ],
  signals: baseSignals,
};

function stubServer(calls: string[], answer: OntologySignals = maintain) {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      calls.push(url);
      const json = (v: unknown) => new Response(JSON.stringify(v), { status: 200 });
      if (url.startsWith("/v1/_ontology/")) return new Response("404 page not found", { status: 404 });
      if (url.startsWith("/v1/_ontology?") && url.includes("signals=all")) return json({ ...state, signals: answer });
      if (url.startsWith("/v1/_ontology")) return json(state);
      return new Response("404 page not found", { status: 404 });
    }),
  );
}

let root: Root | undefined;
let host: HTMLElement | undefined;
afterEach(() => {
  act(() => root?.unmount());
  host?.remove();
  root = undefined;
  host = undefined;
  vi.unstubAllGlobals();
});

async function settle() {
  for (let i = 0; i < 6; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
}

async function render(entry: string, wrap: (n: ReactNode) => ReactNode = (n) => n): Promise<HTMLElement> {
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  await act(async () =>
    root!.render(
      wrap(
        <MemoryRouter initialEntries={[entry]}>
          <Routes>
            <Route element={<Outlet context={{ principal: operator, userId: "" }} />}>
              <Route path="/" element={<OntologySection />} />
            </Route>
          </Routes>
        </MemoryRouter>,
      ),
    ),
  );
  await settle();
  return host;
}

async function click(el: Element | null | undefined) {
  await act(async () => (el as HTMLElement).click());
  await settle();
}

const maintainView = (el: HTMLElement) => el.querySelector('[aria-label="maintenance signals"]') as HTMLElement;
const card = (el: HTMLElement, label: string) => el.querySelector(`section[aria-label="${label}"]`) as HTMLElement;
const button = (scope: Element, label: string) =>
  Array.from(scope.querySelectorAll("button")).find((b) => b.textContent === label);

async function selectRow(el: HTMLElement, name: string, nth = 0) {
  const rows = Array.from(el.querySelectorAll<HTMLElement>('[role="treeitem"] > .etree-row')).filter(
    (r) => r.querySelector(".etree-name")?.textContent === name,
  );
  await click(rows[nth]);
}

describe("the Health tab's maintain signals", () => {
  it("TestOntologyHealth_ReadsTheMaintainSignalsOnlyWhenAsked", async () => {
    const calls: string[] = [];
    stubServer(calls);
    const el = await render("/?section=health");
    const view = maintainView(el);
    expect(view).not.toBeNull();
    expect(calls.some((u) => u.includes("signals="))).toBe(false);

    await click(button(view, "Check"));
    expect(calls.filter((u) => u.includes("signals=all"))).toEqual(["/v1/_ontology?signals=all"]);
    expect(button(view, "Check again")).toBeDefined();
  });

  it("TestOntologyHealth_ShowsOneCardPerSignalWithIdsAndCounts", async () => {
    stubServer([]);
    const el = await render("/?section=health");
    await click(button(maintainView(el), "Check"));

    const recurring = card(el, "Recurring subjects");
    expect(recurring.querySelector('a[href="/documents/doc-acme?scope=tenant&chunk=r-acme"]')?.textContent).toBe("doc-acme");
    expect(recurring.textContent).toContain("Memo");

    const fields = card(el, "Undeclared fields");
    expect(fields.textContent).toContain("2 classes scanned.");
    expect(fields.textContent).toContain("Memo: 40 of 40 chunks read");
    const fieldRow = Array.from(fields.querySelectorAll("tbody td")).map((c) => c.textContent);
    expect(fieldRow).toEqual(["due", "date", "12", "5"]);

    const dups = card(el, "Near duplicates");
    expect(dups.textContent).toContain("Note · rows 3, dependents 2");
    expect(dups.textContent).toContain("Memo · rows 40, dependents 17");
    expect(dups.textContent).toContain("0.75");
    // A pair is named from the page's own entries; an id it does not know stays an id.
    expect(dups.textContent).toContain("cites r-cites ↔ r-refs (name)");

    const unused = card(el, "Unused entries");
    expect(unused.textContent).toContain("6 entries checked.");
    expect(unused.textContent).toContain("The count was incomplete, so no entry is listed");
    expect(unused.querySelector("table")).toBeNull();
  });

  it("TestOntologyHealth_ListsUnusedEntriesWhenTheCountIsComplete", async () => {
    stubServer([], {
      ...maintain,
      unused_entries: { complete: true, checked: 6, entries: [{ chunk_id: "c-note", kind: "class", age_days: 120 }], truncated: true },
    });
    const el = await render("/?section=health");
    await click(button(maintainView(el), "Check"));
    const unused = card(el, "Unused entries");
    expect(Array.from(unused.querySelectorAll("tbody td")).map((c) => c.textContent)).toEqual(["Note c-note", "class", "120"]);
    expect(unused.textContent).toContain("More qualified than are listed.");
  });

  it("TestOntologyHealth_NoMaintainViewWithoutTheDefaultSignals", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response(JSON.stringify({ ...state, signals: undefined }), { status: 200 })),
    );
    const el = await render("/?section=health");
    expect(maintainView(el)).toBeNull();
  });
});

describe("a proposal filed from a maintain signal", () => {
  it("TestOntologyProposal_ClassEditShowsSignalFieldsQuoteAndFiler", async () => {
    stubServer([]);
    const el = await render("/?section=suggestions");
    await selectRow(el, "Memo");
    const c = el.querySelector('[aria-label="change proposal Memo"]') as HTMLElement;
    expect(c).not.toBeNull();
    expect(c.textContent).toContain("signal: fields a class’s chunks carry that the class does not declare");
    expect(c.querySelector("pre")?.textContent).toBe("add fields:\n    due: date");
    expect(c.querySelector("q")?.textContent).toBe("due 2026-12-01");
    expect(c.querySelector('a[href="/agents?run=run-9"]')).not.toBeNull();
  });

  it("TestOntologyProposal_RetireShowsTheMergeTarget", async () => {
    stubServer([]);
    const el = await render("/?section=suggestions");
    await selectRow(el, "Note");
    const c = el.querySelector('[aria-label="change proposal Note"]') as HTMLElement;
    expect(c.textContent).toContain("signal: two entries that look like one thing declared twice");
    expect(c.querySelector("pre")?.textContent).toContain("merge its rows into the class Memo");
  });

  it("TestOntologyProposal_InstanceAddNamesRecurringSubject", async () => {
    stubServer([]);
    const el = await render("/?section=suggestions");
    await selectRow(el, "Acme");
    const c = el.querySelector('[aria-label="proposal Acme"]') as HTMLElement;
    expect(c.textContent).toContain("signal: a subject many documents point at that no instance stands for");
    expect(c.querySelector("q")?.textContent).toBe("Acme signed");
  });
});

describe("the maintain signals in the pseudo-locale", () => {
  const pseudo = (node: ReactNode) => (
    <LoomcycleI18nProvider locale={PSEUDO_LOCALE} catalogs={[pseudoBundle(NAMESPACE, en)]}>
      {node}
    </LoomcycleI18nProvider>
  );
  // Values from the stubbed server, shown as they are.
  const ALLOW: (string | RegExp)[] = [
    // the stubbed quotes, before the names inside them
    "due 2026-12-01",
    "Acme signed",
    /\b(Memo|Note|Acme|cites|due|date|alt|name|class|kb\/ontologist|run-9|doc-acme|doc-onto|r-cites|r-refs|c-memo|c-note)\b/g,
    // the document's section names
    /\b(classes|relations|instances)\b/g,
    "/memory/ontology",
    "Collapse the",
    "Show the",
    "Breadcrumb",
    /^(expand|collapse)$/,
  ];

  it("TestOntologyMaintain_HasNoUntranslatedText", async () => {
    stubServer([]);
    const el = await render("/?section=health", pseudo);
    // The pseudo-locale accents every label, so the view is found by its class.
    await click(el.querySelector(".ontology-maintain > p > button"));
    expect(el.querySelectorAll(".ontology-maintain section").length).toBe(4);
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
  });

  it("TestOntologyMaintainProposals_HaveNoUntranslatedText", async () => {
    stubServer([]);
    const el = await render("/?section=suggestions", pseudo);
    const rows = () => Array.from(el.querySelectorAll<HTMLElement>('[role="treeitem"] [role="group"] .etree-row'));
    expect(rows().length).toBe(3);
    for (let i = 0; i < 3; i++) {
      await click(rows()[i]);
      expect(el.querySelector(".ontology-entry-proposal")).not.toBeNull();
      expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    }
  });
});
