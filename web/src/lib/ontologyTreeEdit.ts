// The taxonomy tree editor's pure parts (RFC HU P3): what the operator reads before a
// gesture is applied, which concepts a gesture may target, and the placements a split
// moves. The page (pages/ontology/SchemeTree.tsx) does the I/O; everything it decides
// is here so it can be tested without a DOM.

import type {
  OntologyConcept,
  OntologyPlacementChange,
  OntologyPlacementOutcome,
  OntologyPlacementsResult,
  OntologyScheme,
} from "../api";
import type { KnowledgeT } from "../i18n/knowledge";
import { englishKnowledgeT } from "./ontologyText";
import { questionsPlanLines } from "./ontologyQuestions";
import type { OntologyPlanResult } from "./ontologyRetirePlan";

/** The tree gestures planned with a fingerprint (retire keeps its own text). */
export type TreeGesture = "rename" | "move" | "merge";

// treeConfirmText is the confirmation of a planned gesture: what it does, the plan's
// risk, the counts of what rests on the entry, the server's notes, and any competency
// question that would stop passing.
export function treeConfirmText(
  gesture: TreeGesture,
  name: string,
  to: string,
  plan: OntologyPlanResult,
  tr: KnowledgeT = englishKnowledgeT,
): string {
  const lines = [tr(`knowledge.ontology.schemeTree.confirm.${gesture}`, { name, to })];
  // A plan of one gesture holds one change; the worst risk is shown if it ever holds more.
  const order = ["none", "stales", "destroys"] as const;
  const risk = plan.changes.reduce<(typeof order)[number]>(
    (worst, ch) => (order.indexOf(ch.risk) > order.indexOf(worst) ? ch.risk : worst),
    "none",
  );
  lines.push(tr(`knowledge.ontology.schemeTree.risk.${risk}`));
  const counts = new Map<string, number>();
  for (const ch of plan.changes) {
    for (const [k, c] of Object.entries(ch.counts)) {
      if (c.n > 0) counts.set(k, Math.max(counts.get(k) ?? 0, c.n));
    }
  }
  const named = [...counts.entries()]
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([k, n]) => `${k.replace(/_/g, " ")}: ${n}`);
  lines.push(
    named.length > 0
      ? tr("knowledge.ontology.change.restsOn", { list: named.join(", ") })
      : tr("knowledge.ontology.change.nothingRests"),
  );
  for (const ch of plan.changes) {
    for (const note of ch.notes ?? []) lines.push(tr("knowledge.ontology.schemeTree.note", { note }));
  }
  if (!plan.complete) {
    lines.push(tr("knowledge.ontology.change.notCounted", { skipped: plan.scopes_skipped ?? 0 }));
  }
  lines.push(...questionsPlanLines(plan.questions, tr));
  return lines.join("\n");
}

/** Why a concept's gestures are off, or null when they are on. */
export type FixedReason = "locked" | "schemeLocked" | "adopted" | "retired";

// fixedReason says why the runtime would refuse renaming, moving, merging, splitting
// or retiring a concept: it, or a broader concept, carries @locked; its scheme is
// @locked or adopted; or it is retired. Adding a narrower concept stays open under an
// adopted scheme (RFC HU §4), so the page asks this only for the other gestures.
export function fixedReason(
  scheme: Pick<OntologyScheme, "locked" | "concepts"> | undefined,
  origin: string | undefined,
  concept: Pick<OntologyConcept, "tag"> & { retired?: boolean },
): FixedReason | null {
  if (concept.retired) return "retired";
  if (scheme?.locked) return "schemeLocked";
  if (origin === "adopted") return "adopted";
  for (const c of scheme?.concepts ?? []) {
    if (c.locked && (c.tag === concept.tag || concept.tag.startsWith(c.tag + "/"))) return "locked";
  }
  return null;
}

/** A concept a move or merge may target, labelled by its path. */
export interface ConceptTarget {
  chunk_id: string;
  tag: string;
  label: string;
}

// conceptTargets lists the concepts of the scheme a concept may move under or merge
// into: in force, with a chunk, never itself or one under it (the runtime refuses a
// cycle and a merge into a narrower concept). A move also leaves out the concept's
// current parent, where it already is; a merge leaves out locked concepts.
export function conceptTargets(
  concepts: OntologyConcept[],
  of: Pick<OntologyConcept, "tag" | "path">,
  mode: "move" | "merge",
): ConceptTarget[] {
  const parentPath = of.path.slice(0, -1).join("/");
  // A merge into a locked concept, or one under a locked concept, is refused.
  const locked = concepts.filter((c) => c.locked).map((c) => c.tag);
  const out: ConceptTarget[] = [];
  for (const c of concepts) {
    if (!c.chunk_id || c.entry_status === "retired") continue;
    if (c.tag === of.tag || c.tag.startsWith(of.tag + "/")) continue;
    if (mode === "move" && c.path.join("/") === parentPath) continue;
    if (mode === "merge" && locked.some((l) => c.tag === l || c.tag.startsWith(l + "/"))) continue;
    out.push({ chunk_id: c.chunk_id, tag: c.tag, label: c.path.join(" › ") });
  }
  return out;
}

// splitChanges is the one placements call a split makes: each chosen document moved
// from the split concept to the new concept it was assigned (by index into newIds).
// A document assigned to a name whose concept was not made is left where it is.
export function splitChanges(
  fromId: string,
  assigned: ReadonlyMap<string, number>,
  newIds: readonly string[],
): OntologyPlacementChange[] {
  const out: OntologyPlacementChange[] = [];
  for (const [documentId, i] of assigned) {
    const to = newIds[i];
    if (to) out.push({ document_id: documentId, add: to, remove: fromId });
  }
  return out;
}

// The outcomes a placements change may come to; any other is shown as the runtime sent it.
const placementOutcomes = ["added", "accepted", "proposed", "moved", "removed", "rejected", "exists", "absent", "refused"] as const;
const isOutcome = (k: string): k is (typeof placementOutcomes)[number] => (placementOutcomes as readonly string[]).includes(k);

// outcomeCounts renders a placements answer's counts as "moved: 3, refused: 1", in a
// stable order (by the outcome's code).
export function outcomeCounts(counts: Record<string, number>, tr: KnowledgeT = englishKnowledgeT): string {
  return Object.entries(counts)
    .filter(([, n]) => n > 0)
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([k, n]) => `${isOutcome(k) ? tr(`knowledge.ontology.schemeTree.placements.outcome.${k}`) : k}: ${n}`)
    .join(", ");
}

/** A placement gesture on documents of one concept: add them to another concept, move
 *  them there (add and remove in one change), or remove them from this one. */
export type PlacementGesture = "add" | "move" | "remove";

// placementChanges is the one placements call a document gesture makes: one change per
// document, concepts named by chunk id. A move is add and remove in one change, so the
// runtime makes or refuses it whole.
export function placementChanges(
  gesture: PlacementGesture,
  documentIds: readonly string[],
  from: string,
  to?: string,
): OntologyPlacementChange[] {
  return documentIds.map((document_id) => {
    switch (gesture) {
      case "add":
        return { document_id, add: to };
      case "move":
        return { document_id, add: to, remove: from };
      case "remove":
        return { document_id, remove: from };
    }
  });
}

// placementTargets lists the concepts documents may be added or moved to: in force, with
// a chunk, never the concept they are on now. Unlike a concept's move, a broader or
// narrower concept is fine: a document may sit on both.
export function placementTargets(concepts: OntologyConcept[], currentTag: string): ConceptTarget[] {
  const out: ConceptTarget[] = [];
  for (const c of concepts) {
    if (!c.chunk_id || c.entry_status === "retired" || c.tag === currentTag) continue;
    out.push({ chunk_id: c.chunk_id, tag: c.tag, label: c.path.join(" › ") });
  }
  return out;
}

/** Why the runtime refused one placements change: its reason code and any detail. */
export interface PlacementRefusal {
  reason: string;
  detail?: string;
}

// placementRefusals picks the refused changes of a placements answer, by document. A
// document named twice keeps its first refusal.
export function placementRefusals(results: readonly OntologyPlacementOutcome[]): Map<string, PlacementRefusal> {
  const out = new Map<string, PlacementRefusal>();
  for (const r of results) {
    if (r.outcome !== "refused" || out.has(r.document_id)) continue;
    out.set(r.document_id, { reason: r.reason ?? "", detail: r.detail });
  }
  return out;
}

// The refusal reasons the placements route documents. Any other code is shown as the
// runtime sent it, so a reason added later still reads.
const placementReasons = [
  "not_found",
  "forbidden",
  "not_projected",
  "retired",
  "run_plane",
  "invalid",
  "statement_rejected",
  "write_refused",
] as const;
const isReason = (r: string): r is (typeof placementReasons)[number] => (placementReasons as readonly string[]).includes(r);

// refusalText renders one refusal: the reason in words where it is known, else its code,
// then the runtime's detail.
export function refusalText(r: PlacementRefusal, tr: KnowledgeT = englishKnowledgeT): string {
  const reason = isReason(r.reason)
    ? tr(`knowledge.ontology.schemeTree.placements.reason.${r.reason}`)
    : r.reason || tr("knowledge.ontology.schemeTree.placements.reason.unknown");
  return r.detail ? tr("knowledge.ontology.schemeTree.placements.withDetail", { reason, detail: r.detail }) : reason;
}

// placementConfirmText is the confirmation of a document gesture, from its dry run: what
// it does and what the changes would come to.
export function placementConfirmText(
  gesture: PlacementGesture,
  count: number,
  from: string,
  to: string,
  dry: Pick<OntologyPlacementsResult, "counts">,
  tr: KnowledgeT = englishKnowledgeT,
): string {
  return [
    tr(`knowledge.ontology.schemeTree.placements.confirm.${gesture}`, { count, from, to }),
    tr("knowledge.ontology.schemeTree.placements.preview", { outcomes: outcomeCounts(dry.counts, tr) }),
  ].join("\n");
}

// willChange says whether a dry run holds anything to write. A call whose every change is
// refused, already held or absent is not sent for real.
export function willChange(counts: Record<string, number>): boolean {
  return Object.entries(counts).some(([k, n]) => n > 0 && !["refused", "exists", "absent"].includes(k));
}
