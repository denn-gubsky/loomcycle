import { describe, expect, it } from "vitest";
import type { OntologyConcept } from "../api";
import type { OntologyPlanResult } from "./ontologyRetirePlan";
import {
  conceptTargets,
  fixedReason,
  outcomeCounts,
  placementChanges,
  placementConfirmText,
  placementRefusals,
  placementTargets,
  refusalText,
  splitChanges,
  treeConfirmText,
  willChange,
} from "./ontologyTreeEdit";

const concept = (path: string[], id: string, extra: Partial<OntologyConcept> = {}): OntologyConcept => ({
  scheme: "topics",
  name: path[path.length - 1],
  path,
  tag: ["topics", ...path].join("/"),
  chunk_id: id,
  ...extra,
});

const concepts = [
  concept(["risk"], "k-risk"),
  concept(["risk", "credit"], "k-credit"),
  concept(["risk", "credit", "retail"], "k-retail"),
  concept(["reporting"], "k-reporting"),
  concept(["old"], "k-old", { entry_status: "retired" }),
];

const plan = (over: Partial<OntologyPlanResult["changes"][number]> = {}, complete = true): OntologyPlanResult => ({
  fingerprint: "fp",
  complete,
  scopes_skipped: complete ? 0 : 2,
  changes: [
    {
      op: "merge",
      entry: { chunk_id: "k-credit", name: "credit", section: "schemes", kind: "concept" },
      risk: "stales",
      counts: {
        placements: { n: 4, effect: "stale", tenant_scope: 4 },
        concept_tags: { n: 0, effect: "stale", tenant_scope: 0 },
        narrower_concepts: { n: 1, effect: "stale", tenant_scope: 1 },
      },
      notes: ["a note from the server"],
      ...over,
    },
  ],
});

describe("treeConfirmText", () => {
  it("TestTreeConfirmText_NamesTheGestureRiskCountsAndNotes", () => {
    const text = treeConfirmText("merge", "credit", "reporting", plan());
    expect(text.split("\n")).toEqual([
      'Merge concept "credit" into "reporting"? Its placements and tags move to "reporting", its narrower concepts move under "reporting", and "credit" is retired.',
      "Risk: stales. A job carries the stored rows to the new place.",
      "What rests on it: narrower concepts: 1, placements: 4.",
      "Note: a note from the server",
    ]);
  });

  it("TestTreeConfirmText_NothingRestingAndAnIncompleteCountAreSaid", () => {
    const text = treeConfirmText("rename", "risk", "Risks", plan({ risk: "none", counts: {}, notes: [] }, false));
    expect(text).toContain('Rename concept "risk" to "Risks"?');
    expect(text).toContain("Risk: none.");
    expect(text).toContain("Nothing rests on it.");
    expect(text).toContain("Not every scope could be counted (2 skipped)");
  });
});

describe("fixedReason", () => {
  it("TestFixedReason_LockedBroaderConceptFixesItsSubtree", () => {
    const scheme = { concepts: [concept(["risk"], "k-risk", { locked: true }), ...concepts.slice(1)] };
    expect(fixedReason(scheme, undefined, { tag: "topics/risk/credit" })).toBe("locked");
    expect(fixedReason(scheme, undefined, { tag: "topics/reporting" })).toBeNull();
    // a tag that only starts with the locked one's text is not under it
    expect(fixedReason(scheme, undefined, { tag: "topics/riskier" })).toBeNull();
  });

  it("TestFixedReason_SchemeLockAdoptionAndRetirementFixEveryConcept", () => {
    expect(fixedReason({ locked: true, concepts }, undefined, { tag: "topics/reporting" })).toBe("schemeLocked");
    expect(fixedReason({ concepts }, "adopted", { tag: "topics/reporting" })).toBe("adopted");
    expect(fixedReason({ concepts }, "declared", { tag: "topics/reporting", retired: true })).toBe("retired");
    expect(fixedReason({ concepts }, "declared", { tag: "topics/reporting" })).toBeNull();
  });
});

describe("conceptTargets", () => {
  it("TestConceptTargets_MergeLeavesOutItselfItsSubtreeAndRetired", () => {
    const ids = conceptTargets(concepts, concepts[1], "merge").map((c) => c.chunk_id);
    expect(ids).toEqual(["k-risk", "k-reporting"]);
  });

  it("TestConceptTargets_MergeLeavesOutLockedConceptsAndTheirSubtrees", () => {
    const withLock = [concept(["risk"], "k-risk", { locked: true }), ...concepts.slice(1)];
    expect(conceptTargets(withLock, concepts[3], "merge").map((c) => c.chunk_id)).toEqual([]);
    expect(conceptTargets(withLock, concepts[3], "move").map((c) => c.chunk_id)).toEqual(["k-risk", "k-credit", "k-retail"]);
  });

  it("TestConceptTargets_MoveAlsoLeavesOutTheCurrentParent", () => {
    const got = conceptTargets(concepts, concepts[1], "move");
    expect(got.map((c) => c.chunk_id)).toEqual(["k-reporting"]);
    expect(got[0].label).toBe("reporting");
    expect(conceptTargets(concepts, concepts[2], "move").map((c) => c.label)).toEqual(["risk", "reporting"]);
  });
});

describe("splitChanges", () => {
  it("TestSplitChanges_MovesEachAssignedDocumentFromTheSplitConcept", () => {
    const assigned = new Map([
      ["d1", 0],
      ["d2", 1],
      ["d3", 2], // its name's concept was not made
    ]);
    expect(splitChanges("k-risk", assigned, ["n-a", "n-b"])).toEqual([
      { document_id: "d1", add: "n-a", remove: "k-risk" },
      { document_id: "d2", add: "n-b", remove: "k-risk" },
    ]);
  });

  it("TestOutcomeCounts_ListsNonZeroOutcomesInOrder", () => {
    expect(outcomeCounts({ refused: 1, moved: 3, added: 0 })).toBe("moved: 3, refused: 1");
  });

  it("TestOutcomeCounts_NamesKnownOutcomesInWordsAndKeepsAnUnknownCode", () => {
    expect(outcomeCounts({ exists: 2, absent: 1, renamed_later: 1 })).toBe("not there: 1, already there: 2, renamed_later: 1");
  });
});

describe("placement editing", () => {
  it("TestPlacementChanges_AddMoveAndRemoveEachNameOneChangePerDocument", () => {
    expect(placementChanges("add", ["d1", "d2"], "k-risk", "k-reporting")).toEqual([
      { document_id: "d1", add: "k-reporting" },
      { document_id: "d2", add: "k-reporting" },
    ]);
    expect(placementChanges("move", ["d1"], "k-risk", "k-reporting")).toEqual([
      { document_id: "d1", add: "k-reporting", remove: "k-risk" },
    ]);
    expect(placementChanges("remove", ["d1"], "k-risk")).toEqual([{ document_id: "d1", remove: "k-risk" }]);
  });

  it("TestPlacementTargets_OffersEveryConceptInForceButTheCurrentOne", () => {
    // unlike a concept's move, its own narrower and broader concepts are fine targets
    expect(placementTargets(concepts, "topics/risk/credit").map((t) => t.chunk_id)).toEqual(["k-risk", "k-retail", "k-reporting"]);
  });

  it("TestPlacementRefusals_KeepsOnlyRefusedChangesByDocument", () => {
    const got = placementRefusals([
      { index: 0, document_id: "d1", outcome: "moved" },
      { index: 1, document_id: "d2", outcome: "refused", reason: "not_projected" },
      { index: 2, document_id: "d3", outcome: "refused", reason: "write_refused", detail: "disk" },
      { index: 3, document_id: "d2", outcome: "refused", reason: "forbidden" },
    ]);
    expect([...got.entries()]).toEqual([
      ["d2", { reason: "not_projected", detail: undefined }],
      ["d3", { reason: "write_refused", detail: "disk" }],
    ]);
  });

  it("TestRefusalText_NamesAKnownReasonAndShowsAnUnknownCodeAsSent", () => {
    expect(refusalText({ reason: "retired" })).toBe("the concept is retired, so nothing new may be placed on it");
    expect(refusalText({ reason: "write_refused", detail: "disk full" })).toBe("the store refused the write (disk full)");
    // a reason the runtime adds later still reads
    expect(refusalText({ reason: "quota_reached" })).toBe("quota_reached");
    expect(refusalText({ reason: "" })).toBe("no reason given");
  });

  it("TestPlacementConfirmText_SaysWhatTheGestureDoesAndTheDryRunOutcomes", () => {
    expect(placementConfirmText("move", 2, "Risk", "Reporting", { counts: { moved: 1, refused: 1 } })).toBe(
      'Move 2 documents from "Risk" to "Reporting"?\nWhat each change would come to: moved: 1, refused: 1.',
    );
    expect(placementConfirmText("remove", 1, "Risk", "", { counts: { removed: 1 } })).toContain(
      'Remove 1 document from "Risk"?',
    );
  });

  it("TestWillChange_IsFalseWhenEveryChangeIsRefusedHeldOrAbsent", () => {
    expect(willChange({ refused: 2, exists: 1, absent: 1 })).toBe(false);
    expect(willChange({ refused: 1, added: 0 })).toBe(false);
    expect(willChange({ refused: 1, rejected: 1 })).toBe(true);
  });
});
