// The taxonomy tree editor's pure parts (RFC HU P3): what the operator reads before a
// gesture is applied, which concepts a gesture may target, and the placements a split
// moves. The page (pages/ontology/SchemeTree.tsx) does the I/O; everything it decides
// is here so it can be tested without a DOM.

import type { OntologyConcept, OntologyPlacementChange, OntologyScheme } from "../api";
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

// outcomeCounts renders a placements answer's counts as "moved: 3, refused: 1", in a
// stable order.
export function outcomeCounts(counts: Record<string, number>): string {
  return Object.entries(counts)
    .filter(([, n]) => n > 0)
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([k, n]) => `${k}: ${n}`)
    .join(", ");
}
