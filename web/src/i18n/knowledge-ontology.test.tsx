// @vitest-environment happy-dom
import { act, type ReactNode } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter, Outlet, Route, Routes } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { LoomcycleI18nProvider, pseudoBundle, PSEUDO_LOCALE } from "@loomcycle/i18n";
import { findUntranslatedText } from "@loomcycle/i18n/testing";
import { NAMESPACE, en } from "./en";
import uk from "./locales/uk";
import type { OntologyResponse, Principal } from "../api";
import OntologySection from "../pages/OntologyPage";

// The ontology pages (RFC HQ P8c) in the pseudo-locale: every catalog string comes
// out accented, so a plain English word left on the page is a literal nobody
// extracted. Each section is opened, and every entry in it, so the detail panes
// (class, relation, scheme, concept, instance, grammar, suggestion), the health
// report, the releases table with a diff and a rollback plan, and the job panel
// are all checked.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const operator = { tenant_id: "t", subject: "ops", scopes: ["substrate:tenant"], is_admin: false, legacy: false } as Principal;

// Data the test renders, and identifiers the page shows as they are. Each is a
// value from the stubbed server, never a word of the page's own.
const ALLOW: (string | RegExp)[] = [
  // the stubbed competency questions (RFC GQ P7.6): their text, document ids and the
  // server's own sentences (first: later entries strip words out of them), then the
  // @expect forms and values
  "Which memos cite the board?",
  "Who owns a ledger?",
  "no document has that key",
  "a question issue",
  "a section issue",
  "/ledgers/main",
  /\b(key|path|work|memo:board|charter#remit|doc-board|doc-ledger)\b/g,
  // entry, subject and agent names in the stubbed ontology
  /\b(Memo|Ledger|Ticket|Gadget|Widget|Circular|Bulletin|Note|Acme|Board|Unit|Topics|Risk|Credit|cites|amends|changes|supervises|refs|ops|Document)\b/g,
  // wire values the page shows verbatim: plan ops, risks and effect counts,
  // entry kinds, signal populations and proposal states, job steps and scopes
  /\b(rename|add|stales|none|stale|typed documents|typed chunks|class|relation|chunk|proposed|chunks_type|user|tenant)\b/g,
  // a typed field's syntax, as an operator writes it in the document
  /\b(enum|required|identity|text)\b/g,
  // the document's path, the server's own sentences and the document's section names
  "/memory/ontology",
  "an issue the server reported",
  "a note from the server",
  "is too short",
  "@domain",
  // a diff shows directive keys and the entry's stored status as they are
  "@norm",
  /^retired$/,
  "Proposed by a run.",
  "the gadget was approved",
  "A device.",
  /\b(classes|relations|schemes|instances|undeclared_types|Lending|Old|glossary|board|unit|run-7)\b/g,
  // field and qualifier names the stubbed ontology declares
  /\b(grade|title|size|number|aspect)\b/g,
  // UTC is kept in English (glossary)
  "UTC",
  // the shared console parts (components/console/parts.tsx, used by the ontology
  // and review panes) are outside this page's files
  "Collapse the",
  "Show the",
  "Breadcrumb",
  /^(expand|collapse)$/,
];

const state: OntologyResponse = {
  tenant: "t",
  path: "/memory/ontology",
  document_id: "doc-onto",
  status: "confirmed",
  confirmed: true,
  provisioned: true,
  ontology_version: 4,
  content_version: "cccccccccccccccc",
  sections: ["classes", "relations", "schemes", "instances"],
  terms: [
    {
      name: "Memo",
      source: "tenant",
      fields: ["title"],
      field_specs: [{ name: "grade", type: "enum", enum: ["a", "b"], required: true }],
      title_pattern: "^M-",
      inherited_directives: { definitions: "glossary" },
      norm: true,
      renamed_from: "Note",
    },
    { name: "Ticket", source: "tenant", entry_status: "retired", issues: ["an issue the server reported"] },
    { name: "Ledger", source: "tenant", locked: true, name_issue: "is too short" },
  ],
  effective: [
    { name: "Memo", source: "tenant", fields: ["title"] },
    { name: "Widget", source: "base", fields: ["size"] },
  ],
  adoptable: ["Widget"],
  class_chunks: { Memo: "c-memo", Ticket: "c-ticket", Ledger: "c-ledger" },
  document_classes: [{ name: "Circular", source: "base", fields: ["number"], document_class: true }],
  relations: [
    {
      name: "cites",
      source: "tenant",
      domain: ["Memo"],
      range: [],
      asymmetric: true,
      dated: true,
      qualifiers: [{ name: "aspect", values: ["x"] }],
      chunk_id: "r-cites",
    },
  ],
  effective_relations: [
    { name: "cites", source: "tenant", domain: ["Memo"] },
    { name: "supervises", source: "reserved", symmetric: true },
  ],
  adoptable_relations: ["supervises"],
  undated_statements: 2,
  schemes: [
    {
      name: "Topics",
      render: true,
      ordered: true,
      chunk_id: "s-topics",
      concepts: [
        { scheme: "Topics", name: "Risk", path: ["Risk"], tag: "topics/risk", rank: 1, chunk_id: "k-risk" },
        {
          scheme: "Topics",
          name: "Credit",
          path: ["Risk", "Credit"],
          tag: "topics/risk/credit",
          alt: ["Lending"],
          retention: "7y",
          acl: "board",
          issues: ["an issue the server reported"],
        },
      ],
    },
  ],
  scheme_mirror_stale: ["topics/risk"],
  questions: [
    { chunk_id: "q1", question: "Which memos cite the board?", groups: ["Board"], sources: [{ form: "key", value: "memo:board" }] },
    {
      chunk_id: "q2",
      question: "Who owns a ledger?",
      sources: [
        { form: "path", value: "/ledgers/main" },
        { form: "work", value: "charter#remit" },
      ],
      issues: ["a question issue"],
    },
  ],
  question_issues: ["a section issue"],
  instances: {
    instances: [
      { name: "Board", class: "Unit", key: "unit:board", state: "adopted" },
      { name: "Acme", class: "Unit", state: "error", note: "a note from the server" },
    ],
    adopted: 1,
    linked: 0,
    renamed: 0,
    statements: 0,
    orphaned: ["Old"],
  },
  instance_adoption: { adopted: 1, linked: 0, renamed: 0, statements: 3 },
  grammars: [
    { name: "refs", class: "Circular", patterns: ["p1"], resolve: "r", scopes: [{ pattern: "s", templates: ["t"] }] },
  ],
  fact_versions: [
    { version: 2, count: 3 },
    { version: 0, count: 1 },
  ],
  proposals: [
    {
      chunk_id: "p-gadget",
      name: "Gadget",
      parent: "Memo",
      status: "proposed",
      body: "Proposed by a run.",
      entry: {
        kind: "class",
        signal: "undeclared_type",
        meaning: "A device.",
        evidence: [{ chunk_id: "k1", quote: "the gadget was approved" }],
        plan: { fingerprint: "f0", risk: "none", would_declare: { typed_chunks: 3 } },
        filed_by: { agent: "kb/ontologist", run_id: "run-7" },
      },
    },
    {
      chunk_id: "p-bulletin",
      name: "Bulletin",
      status: "proposed",
      change: { op: "edit", target: "c-memo", target_name: "Memo", section: "classes", kind: "class", name: "Note", meaning: "m" },
    },
    {
      chunk_id: "p-scheme",
      name: "Risk",
      status: "proposed",
      section: "schemes",
      scheme: { header: { domain: "d" }, concepts: 2, outline: [{ level: 1, name: "Risk" }] },
    },
    { chunk_id: "p-old", name: "Note", status: "rejected", parent: "Memo" },
  ],
  signals: {
    ontology: { document_id: "doc-onto", confirmed: true, fingerprint: "f0" },
    complete: false,
    scopes_counted: 2,
    scopes_skipped: 1,
    undeclared_types: [
      { type: "Gadget", population: "chunk", n: 5, tenant_scope: 3, other_scopes: 2, documents: 2, sample: [], proposal: "proposed" },
    ],
    undeclared_kinds: [
      { kind: "amends", n: 2, by_status: {}, tenant_scope: 1, other_scopes: 1, ends: [{ from: "Memo", to: "", n: 2 }], sample: [], proposal: "" },
    ],
    invalid_ends: [{ kind: "cites", from: "Ticket", to: "Memo", n: 1, domain: [], range: ["Memo"], sample: [] }],
    truncated: ["undeclared_types"],
    private: { types: 1, type_rows: 4, kinds: 1, kind_statements: 2, ends: 1 },
  },
};

const releases = [
  { seq: 3, content_version: "cccccccccccccccc", fingerprint: "f3", reason: "apply", created_at: 1764000000000000000, entries: 12, redacted: true },
  { seq: 2, content_version: "bbbbbbbbbbbbbbbb", fingerprint: "f2", reason: "confirm", created_at: 1763990000000000000, entries: 11, actor: "ops" },
];

const diff = {
  tenant: "t",
  from: { seq: 2, content_version: "bbbbbbbbbbbbbbbb" },
  to: { seq: 3, content_version: "cccccccccccccccc" },
  changes: [
    {
      chunk_id: "c-memo",
      kind: "class",
      change: "changed",
      changed: ["renamed", "status", "directives"],
      before: { name: "Note", directives: { norm: true } },
      after: { name: "Memo", status: "retired", directives: {} },
    },
    { chunk_id: "c-gadget", kind: "class", change: "added", after: { name: "Gadget", parent_name: "Memo", meaning: "m" } },
  ],
};

const questionsRun = {
  ran: 2,
  pass: 1,
  fail: 1,
  unresolved: 0,
  not_run: 0,
  complete: false,
  top_documents: 10,
  backend: "vector",
  unavailable: "a note from the server",
  issues: ["an issue the server reported"],
  note: "a note from the server",
  questions: [
    {
      chunk_id: "q1",
      question: "Which memos cite the board?",
      groups: ["Board"],
      result: "pass",
      sources: [{ form: "key", value: "memo:board", document_id: "doc-board", rank: 1, out_of_force: true }],
      out_of_force: true,
      would_fail: true,
    },
    {
      chunk_id: "q2",
      question: "Who owns a ledger?",
      result: "fail",
      sources: [
        { form: "path", value: "/ledgers/main", document_id: "doc-ledger" },
        { form: "work", value: "charter#remit", issue: "no document has that key" },
      ],
      out_of_force: true,
      would_fail: false,
    },
  ],
};

const plan = {
  tenant: "t",
  fingerprint: "fp1",
  complete: false,
  questions: questionsRun,
  scopes_skipped: 1,
  new_issues: ["an issue the server reported"],
  changes: [
    {
      op: "rename",
      entry: { chunk_id: "c-note", name: "Note", section: "classes", kind: "class" },
      risk: "stales",
      counts: { typed_documents: { n: 4, effect: "stale", tenant_scope: 4 } },
      release: 2,
    },
    { op: "add", entry: { chunk_id: "c-old", name: "Ticket", section: "classes", kind: "class" }, risk: "none", counts: {}, release: 2 },
  ],
};

const job = {
  id: "j1",
  kind: "class_rename",
  entry: "c-memo",
  from: ["Bulletin"],
  to: "Circular",
  state: "running",
  step: "chunks_type",
  scope: "user",
  scopes_done: 1,
  scopes_total: 3,
  remaining: 12,
  done: { chunks_type: 2 },
  updated_at: 1764000000000000000,
};

function stubServer() {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      const json = (v: unknown) => new Response(JSON.stringify(v), { status: 200 });
      if (url === "/v1/_ontology/job") return json({ tenant: "t", job });
      if (url === "/v1/_ontology/releases") return json({ tenant: "t", releases });
      if (url.startsWith("/v1/_ontology/releases/diff")) return json(diff);
      if (url === "/v1/_ontology/plan") return json(plan);
      if (url.startsWith("/v1/_ontology/releases/"))
        return json({ tenant: "t", release: releases[0], export_md: "# Ontology", plan_summary: { op: "apply" } });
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

async function render(node: ReactNode): Promise<HTMLElement> {
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  await act(async () => root!.render(node));
  await settle();
  return host;
}

const page = (entry: string, wrap: (n: ReactNode) => ReactNode) =>
  wrap(
    <MemoryRouter initialEntries={[entry]}>
      <Routes>
        <Route element={<Outlet context={{ principal: operator, userId: "alice" }} />}>
          <Route path="/" element={<OntologySection />} />
        </Route>
      </Routes>
    </MemoryRouter>,
  );

const pseudo = (node: ReactNode) => (
  <LoomcycleI18nProvider locale={PSEUDO_LOCALE} catalogs={[pseudoBundle(NAMESPACE, en)]}>
    {node}
  </LoomcycleI18nProvider>
);

async function click(el: Element | null | undefined) {
  await act(async () => (el as HTMLElement).click());
  await settle();
}

// The entry rows of the open section (the section rows are depth 0).
const entryRows = (el: HTMLElement) =>
  Array.from(el.querySelectorAll<HTMLElement>('[role="treeitem"] [role="group"] .etree-row'));

const SECTIONS = [
  "suggestions",
  "classes",
  "document-classes",
  "relations",
  "schemes",
  "instances",
  "grammars",
  "questions",
  "health",
  "releases",
];

describe("the ontology pages in the pseudo-locale", () => {
  for (const section of SECTIONS) {
    it(`TestKnowledgeOntology_${section}HasNoUntranslatedText`, async () => {
      stubServer();
      const el = await render(page(`/?section=${section}`, pseudo));
      expect(el.querySelector(".console-detail")).not.toBeNull();
      expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
      // Every entry of the section, opened in the detail pane.
      const n = entryRows(el).length;
      if (section !== "health" && section !== "releases" && section !== "questions") expect(n).toBeGreaterThan(0);
      for (let i = 0; i < n; i++) {
        await click(entryRows(el)[i]);
        expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
      }
    });
  }

  it("TestKnowledgeOntology_ReleasesDiffAndRollbackPlanHaveNoUntranslatedText", async () => {
    stubServer();
    const el = await render(page("/?section=releases", pseudo));
    const rows = el.querySelectorAll("table.ontology-releases tbody tr");
    expect(rows.length).toBe(2);
    const buttons = Array.from(rows[0].querySelectorAll("button"));
    // diff from the previous release, then the rollback plan of the newest
    await click(buttons[1]);
    await click(buttons[3]);
    expect(el.querySelector(".ontology-release-diff")).not.toBeNull();
    expect(el.querySelector(".ontology-rollback")).not.toBeNull();
    // the release view
    await click(buttons[0]);
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
  });

  it("TestKnowledgeOntology_QuestionsRunHasNoUntranslatedText", async () => {
    stubServer();
    const el = await render(page("/?section=questions", pseudo));
    const run = el.querySelector(".console-detail .settings-row-actions button");
    expect(run).not.toBeNull();
    await click(run);
    expect(el.querySelector(".ontology-questions-summary")).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
  });

  it("TestKnowledgeOntology_FormatHelpIsTranslated", async () => {
    stubServer();
    const el = await render(page("/?section=classes", pseudo));
    const help = Array.from(el.querySelectorAll("details")).find((d) => d.querySelector("code")?.textContent === "@section classes");
    expect(help).toBeDefined();
    expect(findUntranslatedText(help!, { allow: ALLOW })).toEqual([]);
  });
});

describe("the ontology pages in Ukrainian", () => {
  it("TestKnowledgeOntology_UkrainianBundleRendersUkrainian", async () => {
    stubServer();
    const el = await render(
      page("/?section=classes", (n) => (
        <LoomcycleI18nProvider locale="uk" catalogs={[uk]}>
          {n}
        </LoomcycleI18nProvider>
      )),
    );
    expect(el.querySelector("h2")?.textContent).toBe("Онтологія");
    expect(el.textContent).toContain("Повернути в чернетку");
  });
});
