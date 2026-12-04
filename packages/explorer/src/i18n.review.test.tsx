// @vitest-environment happy-dom
// The knowledge-base panels in the pseudo-locale: Connections with its bulk
// review, the References list, a statement's envelope and its Accept / Reject,
// classification and the change-type modal. Text left in plain English skipped
// the catalog.
import { act, type ReactNode } from "react";
import { describe, expect, it, vi } from "vitest";
import { findUntranslatedText } from "@loomcycle/i18n/testing";
import { ExplorerRoot, type ExplorerLocale } from "./components/ExplorerRoot";
import Connections from "./components/Connections";
import CrossReferences from "./components/CrossReferences";
import Classification from "./components/Classification";
import SubjectTypeModal from "./components/SubjectTypeModal";
import uk from "./locales/uk";
import ru from "./locales/ru";
import { FIXTURE_TEXT, click, pseudoProps, render, settle, stubDataLayer } from "./i18n/testkit";
import type { DocRulingAnswer, ExplorerDataLayer } from "./lib/dataLayer";
import type { RulingRequest } from "./lib/ruling";
import type { AcceptClassificationAnswer, ChunkDetail, ClassifyAnswer, DocEdge } from "./types";

// The graph draws through mermaid, which is the viewer's (and too heavy for
// happy-dom); its toggle and "show all" are what this area owns.
vi.mock("./components/Mermaid", () => ({ default: () => null }));

// ---- Fixture data: titles, ontology names, quotes, reasons. None of it is
// the package's own text, so none of it is translated.
const ALLOW: ReadonlyArray<string | RegExp> = [
  ...FIXTURE_TEXT,
  "Article 12", "Law 2297-VI", "Section 4", "Preamble", "cites", "alice", "fits the rule",
  "The rule applies here", "Statute", "Decree", "Law", "Ministry", "Public law", "law-public",
  "Person", "Company", "Acme", "acme-key", "a runtime warning", "Rule matched the title",
  "permission denied by the test",
];

// A proposal filed from the document: an ontology kind (shown as written).
const proposal = (over: Partial<DocEdge> = {}): DocEdge => ({
  id: "s1",
  from_id: "c1",
  to_id: "c9",
  kind: "cites",
  status: "proposed",
  from_document_id: "arch",
  to_document_id: "other",
  from_title: "Article 12",
  to_title: "Law 2297-VI",
  ...over,
});

// A statement carrying every part of the envelope a row shows.
const NS = 1_700_000_000_000_000_000;
const fullStatement = {
  status: "proposed" as const,
  method: "import",
  judged_at: NS,
  judged_by: "alice",
  judge_reason: "fits the rule",
  valid_at: NS,
  invalid_at: NS + 86_400_000_000_000,
  evidence: [
    { id: "e1", quote: "The rule applies here", part: "title" as const, created_at: NS },
    { id: "e2", quote: "The rule applies here", stale: true, created_at: NS },
  ],
  evidence_count: 5,
};

// A bulk ruling over a queue of `size` proposals: dry runs count, real calls
// rule up to 1,000 with one failure, and a ruling can be reverted.
function reviewLayer(size: number): Partial<ExplorerDataLayer> {
  let left = size;
  return {
    documentRuleStatements: vi.fn(async (req: RulingRequest<unknown>): Promise<DocRulingAnswer> => {
      const selected = Math.min(left, 1000);
      const base = { dry_run: req.dry_run, matched: left, selected, skipped: 2, to_rule: selected, ruled: 0, failed: 0 };
      if (req.dry_run) return { ...base, sample: [proposal()] };
      left -= selected;
      return { ...base, ruled: selected - 1, failed: 1, ruling_id: `r${left}` };
    }),
    documentRevertRuling: vi.fn(async () => ({ ruling_id: "r", reverted: 3, changed: 1, items: [] })),
  };
}

function layer(extra: Partial<ExplorerDataLayer>): ExplorerDataLayer {
  const base = stubDataLayer();
  return new Proxy(base, {
    get: (t, k) => (k in extra ? extra[k as keyof ExplorerDataLayer] : t[k as keyof ExplorerDataLayer]),
    has: (t, k) => k in extra || k in t,
  });
}

function connectionsLayer(relatedFails: boolean, queue = 1500): ExplorerDataLayer {
  return layer({
    documentBacklinks: vi.fn(async () => ({
      backlinks: [
        { from_id: "c2", kind: "references", auto: true, from_title: "Section 4", from_document_id: "arch", ...fullStatement },
        { from_id: "c3", kind: "mentions", auto: false, from_title: "Preamble", from_document_id: "other" },
      ],
    })),
    documentRelated: relatedFails
      ? vi.fn(async () => Promise.reject(new Error("no embedder configured")))
      : vi.fn(async () => ({ related: [{ chunk_id: "c4", score: 0.8765, title: "Section 4", document_id: "arch" }] })),
    documentUnlinkedMentions: vi.fn(async () => ({
      unlinked_mentions: [{ chunk_id: "c5", title: "Preamble", document_id: "arch" }],
      truncated: true,
    })),
    ...reviewLayer(queue),
  } as Partial<ExplorerDataLayer>);
}

function root(data: ExplorerDataLayer, node: ReactNode, locale: ExplorerLocale = pseudoProps()) {
  return render(
    <ExplorerRoot dataLayer={data} {...locale}>
      {node}
    </ExplorerRoot>,
  );
}

function connections(proposals: DocEdge[] = [proposal()]) {
  return (
    <Connections
      documentId="arch"
      selectedId="c1"
      scope="tenant"
      onSelectChunk={() => {}}
      onOpenDocument={() => {}}
      review={{ proposals, scope: "tenant", incomplete: false, onChanged: () => {} }}
    />
  );
}

const untranslated = (el: Element) => findUntranslatedText(el, { allow: ALLOW });

async function typeInto(el: Element | null | undefined, value: string, event = "input") {
  if (!el) throw new Error("typeInto: no element");
  const proto = el instanceof HTMLSelectElement ? HTMLSelectElement.prototype : HTMLInputElement.prototype;
  await act(async () => {
    Object.getOwnPropertyDescriptor(proto, "value")!.set!.call(el, value);
    el.dispatchEvent(new Event(event, { bubbles: true }));
  });
  await settle();
}

describe("the Connections panel and its bulk review", () => {
  it("TestConnections_PseudoLocale_EveryListAndStateIsTranslated", async () => {
    const data = connectionsLayer(true);
    const el = await root(data, connections());
    expect(untranslated(el)).toEqual([]);
    await click(el.querySelector(".doc-conn-toggle"));
    // The lists, a backlink's whole statement envelope, the embedder note.
    expect(el.querySelector(".doc-stmt-evidence")).not.toBeNull();
    expect(el.querySelector(".doc-conn-more")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
  });

  it("TestConnections_PseudoLocale_RelatedScoresAreTranslated", async () => {
    const data = connectionsLayer(false);
    const el = await root(data, connections());
    await click(el.querySelector(".doc-conn-toggle"));
    expect(el.querySelector(".doc-conn-score")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
  });

  it("TestConnections_PseudoLocale_NoChunkSelectedAndNoProposals", async () => {
    const data = connectionsLayer(true);
    const el = await root(
      data,
      <Connections
        documentId="arch"
        scope="tenant"
        onSelectChunk={() => {}}
        review={{ proposals: [], scope: "tenant", incomplete: false, onChanged: () => {} }}
      />,
    );
    await click(el.querySelector(".doc-conn-toggle"));
    expect(untranslated(el)).toEqual([]);
  });

  it("TestProposalReview_PseudoLocale_ReasonConfirmResultAndUndo", async () => {
    const data = connectionsLayer(true);
    const el = await root(data, connections());
    await click(el.querySelector(".doc-conn-toggle"));

    // Reject: the reason step.
    await click(el.querySelectorAll(".doc-bulk-bar button.danger")[1]);
    expect(el.querySelector(".doc-bulk-step input")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
    await typeInto(el.querySelector(".doc-bulk-step input"), "fits the rule");
    await click(el.querySelector(".doc-bulk-step button[type=submit]"));

    // The confirm: 1,500 in two rulings, two skipped.
    expect(el.querySelector(".doc-bulk-confirm")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
    await click(el.querySelector(".doc-bulk-confirm button.danger"));
    // The second chunk's dry run asks again only if the queue grew; it did not.
    await settle();
    expect(el.querySelector(".doc-bulk-result")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);

    // Undo.
    await click(el.querySelector(".doc-bulk-result button"));
    expect(untranslated(el)).toEqual([]);
  });

  it("TestProposalReview_PseudoLocale_NothingToRule", async () => {
    const data = connectionsLayer(true, 0);
    const el = await root(data, connections());
    await click(el.querySelector(".doc-conn-toggle"));
    await click(el.querySelectorAll(".doc-bulk-bar button")[2]);
    expect(el.querySelector(".doc-bulk-result")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
  });
});

describe("the References list", () => {
  const edges: DocEdge[] = [
    proposal({ from_id: "c1", to_id: "c2", kind: "references", ...fullStatement }),
    ...Array.from({ length: 25 }, (_, i) => proposal({ id: `x${i}`, from_id: `a${i}`, to_id: `b${i}`, status: "asserted" })),
  ];

  it("TestCrossReferences_PseudoLocale_ListGraphToggleAndReview", async () => {
    const el = await root(
      stubDataLayer(),
      <CrossReferences
        edges={edges}
        documentId="arch"
        selectedId="c1"
        incomplete
        onSelectChunk={() => {}}
        onOpenDocument={() => {}}
        onRuleStatement={async () => {}}
      />,
    );
    expect(el.querySelector(".doc-refs-incomplete")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
    // The graph's toggle opens "show all".
    await click(el.querySelector(".doc-graph-toggle"));
    expect(el.querySelector(".doc-graph-more")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
    await click(el.querySelector(".doc-graph-more"));
    expect(untranslated(el)).toEqual([]);
    // Reject… opens the reason field.
    await click(el.querySelectorAll(".doc-stmt-review button")[1]);
    expect(el.querySelector(".doc-stmt-review input")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
  });

  it("TestCrossReferences_PseudoLocale_ChunkWithNoLinks", async () => {
    const el = await root(
      stubDataLayer(),
      <CrossReferences edges={edges} documentId="arch" selectedId="zz" onSelectChunk={() => {}} />,
    );
    expect(el.querySelector(".doc-refs-empty")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
  });
});

describe("classification", () => {
  const answer: ClassifyAnswer = {
    document_id: "arch",
    write: "report",
    result: "classified",
    class: "Statute",
    live: true,
    work_key: "law-public",
    fields: { n: "2297" },
    issued_by: [{ instance: "Ministry", quote: "Rule matched the title" }],
    concepts: [{ concept: "Public law", tag: "law-public", share: 0.42 }],
    steps: [
      {
        step: "rules",
        chosen: "Statute",
        method: "r",
        reason: "Rule matched the title",
        candidates: [{ class: "Statute", quote: "The rule applies here", from: "h1" }],
      },
      { step: "vote", neighbours: 3, candidates: [{ class: "Decree", votes: 2, share: 0.5 }] },
    ],
    statements: [{ id: "st1", status: "proposed", created: true }],
    warnings: ["a runtime warning"],
  };
  const accepted: AcceptClassificationAnswer = {
    document_id: "arch",
    type: "Statute",
    tags: ["law-public"],
    accepted_statements: ["st1", "st2"],
    type_pending: true,
    skipped_type: "Decree",
    skipped_statements: ["st3"],
    skipped_tags: ["law-public"],
    warnings: ["a runtime warning"],
  };
  const pendingFields = { classification: { proposed_type: "Statute", proposed_tags: ["law-public"], statements: ["st1", "st2"] } };

  function classify(rootFields: unknown = pendingFields) {
    return (
      <Classification
        documentId="arch"
        scope="tenant"
        rootFields={rootFields}
        requestKey={1}
        onClose={() => {}}
        onChanged={() => {}}
      />
    );
  }

  it("TestClassification_PseudoLocale_ReportPendingAndAccepted", async () => {
    const data = layer({
      documentClassify: vi.fn(async () => answer),
      documentAcceptClassification: vi.fn(async () => accepted),
    });
    const el = await root(data, classify());
    expect(el.querySelector(".doc-classify-rows")).not.toBeNull();
    expect(el.querySelector(".doc-classify-pending")).not.toBeNull();
    // The step candidates sit in a closed <details>: still in the DOM.
    expect(untranslated(el)).toEqual([]);
    await click(el.querySelector(".doc-classify-pending button"));
    expect(el.querySelector(".doc-classify-notice")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
  });

  it("TestClassification_PseudoLocale_RefusalsAndOtherResults", async () => {
    const refused = layer({
      documentClassify: vi.fn(async () => Promise.reject(new Error("nothing_pending"))),
      documentAcceptClassification: vi.fn(async () => Promise.reject(new Error("nothing_pending"))),
    });
    let el = await root(refused, classify());
    await click(el.querySelector(".doc-classify-pending button"));
    expect(el.querySelectorAll(".doc-classify-err").length).toBe(2);
    expect(untranslated(el)).toEqual([]);

    for (const result of ["proposed", "kept", "unclassified"] as const) {
      const data = layer({
        documentClassify: vi.fn(async () => ({ ...answer, result, write: "propose" as const, live: false })),
        documentAcceptClassification: vi.fn(async () => ({ document_id: "arch", accepted_statements: [] })),
      });
      el = await root(data, classify());
      await click(el.querySelector(".doc-classify-pending button"));
      expect(untranslated(el)).toEqual([]);
    }
  });
});

describe("changing a subject's type", () => {
  const chunk: ChunkDetail = {
    id: "r".repeat(32),
    document_id: "arch",
    position: 0,
    revision: 1,
    title: "Acme",
    type: "Company",
    entity: { natural_key: "acme-key" },
    body: "",
  } as ChunkDetail;

  it("TestSubjectTypeModal_PseudoLocale_PickerAndNotice", async () => {
    let resolveTypes: (t: string[]) => void = () => {};
    const data = layer({
      documentEntityTypes: vi.fn(() => new Promise<string[]>((r) => (resolveTypes = r))),
      documentUpdateChunk: vi.fn(async () => ({ ...chunk, type: "Person", not_announced: "permission denied by the test" })),
    });
    const el = await root(data, <SubjectTypeModal chunk={chunk} scope="tenant" onClose={() => {}} onSaved={() => {}} />);
    // Loading the types.
    expect(el.querySelector(".doc-empty-body")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
    await act(async () => resolveTypes(["Company", "Person"]));
    await settle();
    await typeInto(el.querySelector("select"), "Person", "change");
    await click(el.querySelector("button[type=submit]"));
    expect(el.querySelector(".modal-err")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
  });

  it("TestSubjectTypeModal_PseudoLocale_UntitledSubject", async () => {
    const data = layer({ documentEntityTypes: vi.fn(async () => ["Company"]) });
    const el = await root(data, <SubjectTypeModal chunk={{ ...chunk, title: "" }} scope="tenant" onClose={() => {}} onSaved={() => {}} />);
    expect(untranslated(el)).toEqual([]);
  });
});

describe("Ukrainian and Russian", () => {
  it("TestConnections_Uk_ShowsUkrainianWordsAndKinds", async () => {
    const data = connectionsLayer(true);
    const el = await root(data, connections(), { locale: "uk", catalogs: [uk] });
    await click(el.querySelector(".doc-conn-toggle"));
    expect(el.textContent).toContain("Зворотні посилання");
    expect(el.textContent).toContain("посилається на");
    expect(el.textContent).toContain("семантичний пошук не налаштовано");
    // A kind an ontology declares shows as it is written.
    expect(el.textContent).toContain("cites");
  });

  it("TestBulkConfirm_Ru_PluralFollowsTheCount", async () => {
    const data = connectionsLayer(true);
    const el = await root(data, connections(), { locale: "ru", catalogs: [ru] });
    await click(el.querySelector(".doc-conn-toggle"));
    await click(el.querySelectorAll(".doc-bulk-bar button")[2]);
    expect(el.querySelector(".doc-bulk-confirm")?.textContent).toContain("Принять 1500 утверждений из этого документа");
  });
});
