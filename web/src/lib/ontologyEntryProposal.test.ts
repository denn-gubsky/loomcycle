import { describe, expect, it } from "vitest";
import type { OntologyProposal, OntologyResponse, OntologySignals } from "../api";
import {
  entryDirectiveLines,
  entryEvidence,
  entryPlanText,
  entrySignalLabel,
  evidenceHref,
  filedByHref,
  kbOntologistReportHref,
  keepSignals,
  proposalCounts,
  proposalCountsText,
  replanText,
} from "./ontologyEntryProposal";

const signals: OntologySignals = {
  ontology: { document_id: "d", confirmed: true, fingerprint: "f" },
  complete: true,
  scopes_counted: 2,
  scopes_skipped: 0,
  undeclared_types: [
    { type: "Gadget", population: "chunk", n: 5, tenant_scope: 3, other_scopes: 2, documents: 2, sample: [], proposal: "proposed" },
    { type: "gadget", population: "document", n: 4, tenant_scope: 4, other_scopes: 0, documents: 4, sample: [], proposal: "proposed" },
    { type: "Widget", population: "chunk", n: 9, tenant_scope: 9, other_scopes: 0, documents: 1, sample: [], proposal: "" },
  ],
  undeclared_kinds: [
    { kind: "approves", n: 7, by_status: { accepted: 7 }, tenant_scope: 6, other_scopes: 1, ends: [], sample: [], proposal: "proposed" },
  ],
  invalid_ends: [],
  truncated: [],
  private: { types: 0, type_rows: 0, kinds: 0, kind_statements: 0, ends: 0 },
};

const proposal = (p: Partial<OntologyProposal>): OntologyProposal => ({
  chunk_id: "c1",
  name: "Gadget",
  status: "proposed",
  ...p,
});

describe("proposalCounts", () => {
  it("sums a class's type over every population, case folded, documents the largest", () => {
    const c = proposalCounts(proposal({ entry: { kind: "class" } }), signals);
    expect(c).toEqual({ rows: 9, documents: 4, tenant: 7, other: 2 });
    expect(proposalCountsText(c!)).toBe("9 rows in 4 documents · 7 in the tenant scope, 2 in other scopes");
  });

  it("reads a relation's kind, with no documents", () => {
    const c = proposalCounts(proposal({ name: "approves", entry: { kind: "relation" } }), signals);
    expect(c).toEqual({ rows: 7, tenant: 6, other: 1 });
    expect(proposalCountsText(c!)).toBe("7 statements · 6 in the tenant scope, 1 in other scopes");
  });

  it("takes a plain proposal's kind from its section", () => {
    expect(proposalCounts(proposal({ name: "approves", section: "relations" }), signals)?.rows).toBe(7);
  });

  it("is null without signals or for a name they do not list", () => {
    expect(proposalCounts(proposal({}), undefined)).toBeNull();
    expect(proposalCounts(proposal({ name: "Nothing" }), signals)).toBeNull();
    // A class named like a kind is not the kind.
    expect(proposalCounts(proposal({ name: "approves", entry: { kind: "class" } }), signals)).toBeNull();
  });
});

describe("the entry's own data", () => {
  it("labels the signal, and passes an unknown one through", () => {
    expect(entrySignalLabel("undeclared_type")).toBe("type in use that no class declares");
    expect(entrySignalLabel("something_new")).toBe("something_new");
    expect(entrySignalLabel(undefined)).toBe("");
  });

  it("writes directives as the document carries them", () => {
    expect(
      entryDirectiveLines({ kind: "relation", directives: [{ name: "domain", value: "Memo" }, { name: "symmetric" }] }),
    ).toEqual(["@domain Memo", "@symmetric"]);
  });

  it("shows at most five quotes", () => {
    const evidence = Array.from({ length: 7 }, (_, i) => ({ chunk_id: `k${i}`, quote: `q${i}` }));
    expect(entryEvidence({ kind: "class", evidence }).map((e) => e.chunk_id)).toEqual(["k0", "k1", "k2", "k3", "k4"]);
  });

  it("states the plan as filed: risk and what would become declared", () => {
    expect(entryPlanText({ fingerprint: "f", risk: "none", would_declare: { typed_documents: 2, typed_chunks: 0, statements_of_kind: 3 } })).toBe(
      "risk none · would become declared: statements of kind 3, typed documents 2 (tenant scope, when filed)",
    );
    expect(entryPlanText({ fingerprint: "f", risk: "" })).toBe(
      "risk none · nothing stored would become declared (tenant scope, when filed)",
    );
  });

  it("states a live plan with its scopes", () => {
    expect(
      replanText({
        fingerprint: "f",
        complete: false,
        scopes_skipped: 2,
        changes: [
          {
            op: "add",
            entry: { chunk_id: "c1", name: "Gadget", section: "classes", kind: "class" },
            risk: "none",
            counts: { typed_chunks: { n: 5, effect: "declared", tenant_scope: 3, other_scopes: 2 }, typed_documents: { n: 0, effect: "declared", tenant_scope: 0 } },
          },
        ],
      }),
    ).toBe("risk none · would become declared: typed chunks 5 (3 tenant, 2 other) · not every scope counted (2 skipped)");
  });
});

describe("links", () => {
  it("opens the filing run, a quote's chunk at tenant scope, and kb/ontologist in report mode", () => {
    expect(filedByHref("run 1")).toBe("/agents?run=run%201");
    expect(evidenceHref("doc/1", "ch 2")).toBe("/documents/doc%2F1?scope=tenant&chunk=ch%202");
    const u = new URL(kbOntologistReportHref(), "http://x");
    expect(u.pathname).toBe("/run");
    expect(u.searchParams.get("agent")).toBe("kb/ontologist");
    expect(JSON.parse(u.searchParams.get("prompt")!)).toEqual({ mode: "report" });
  });
});

describe("keepSignals", () => {
  const state = (s?: OntologySignals) => ({ tenant: "t", signals: s }) as unknown as OntologyResponse;
  it("carries the last read's signals across an answer that has none", () => {
    expect(keepSignals(state(signals), state()).signals).toBe(signals);
  });
  it("takes new signals, and none when there were none", () => {
    const fresh = { ...signals, scopes_counted: 9 };
    expect(keepSignals(state(signals), state(fresh)).signals).toBe(fresh);
    expect(keepSignals(null, state()).signals).toBeUndefined();
  });
});
