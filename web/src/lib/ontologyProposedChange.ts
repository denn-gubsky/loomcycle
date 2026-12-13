import type { ProposedChange } from "../api";
import type { OntologyPlanResult } from "./ontologyRetirePlan";
import type { KnowledgeT } from "../i18n/knowledge";
import { englishKnowledgeT } from "./ontologyText";
import { questionsPlanLines } from "./ontologyQuestions";

/** One change the plan route takes (POST /v1/_ontology/plan): a direct change of an
 *  entry, or an open proposal by its chunk id (RFC GQ P4.3), which the runtime plans as
 *  the direct changes accepting it makes. */
export type OntologyPlanChange =
  | { op: "retire" | "rename" | "move" | "edit"; entry: string; name?: string; parent?: string; body?: string }
  | { op: "proposal"; id: string }
  // RFC HU P3: merge concept `entry` into concept `into` of the same scheme (a class
  // merge plans the same op).
  | { op: "merge"; entry: string; into: string }
  // RFC GQ P5.7: roll the ontology back to release seq; the request's only change.
  | { op: "release"; seq: number }
  // RFC GM P1.5 PR7: move a scheme's concepts into a scheme document (parent: an empty
  // tenant document; omitted, the move creates one) or back inline. A plan's only change.
  | { op: "move_scheme"; entry: string; parent?: string };

// changeConfirmText is what the operator reads before accepting a change proposal: the
// change, and what the plan found resting on it.
export function changeConfirmText(
  c: ProposedChange,
  plan: OntologyPlanResult | null,
  tr: KnowledgeT = englishKnowledgeT,
): string {
  const lines = [
    tr("knowledge.ontology.change.acceptConfirm", { kind: c.kind, name: c.target_name }),
    proposedChangeText(c, tr),
  ];
  // A proposal that renames and moves (or renames and edits) one entry plans as several
  // changes of that entry, each counting the same dependents: per entry take the largest
  // count of each kind, and sum only across different entries.
  const perEntry = new Map<string, Map<string, number>>();
  for (const ch of plan?.changes ?? []) {
    const entry = perEntry.get(ch.entry.chunk_id) ?? new Map<string, number>();
    perEntry.set(ch.entry.chunk_id, entry);
    for (const [k, v] of Object.entries(ch.counts)) {
      if (v.n > 0 && v.effect !== "kept") entry.set(k, Math.max(entry.get(k) ?? 0, v.n));
    }
  }
  const counts = new Map<string, number>();
  for (const entry of perEntry.values()) {
    for (const [k, n] of entry) counts.set(k, (counts.get(k) ?? 0) + n);
  }
  const named = [...counts.entries()]
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([k, n]) => `${k.replace(/_/g, " ")}: ${n}`);
  if (plan)
    lines.push(
      named.length > 0
        ? tr("knowledge.ontology.change.restsOn", { list: named.join(", ") })
        : tr("knowledge.ontology.change.nothingRests"),
    );
  if (plan && !plan.complete) {
    lines.push(tr("knowledge.ontology.change.notCounted", { skipped: plan.scopes_skipped ?? 0 }));
  }
  lines.push(...questionsPlanLines(plan?.questions, tr));
  return lines.join("\n");
}

// proposedChangeText is what a change or retire proposal (RFC GQ P4.1) would do to the
// entry it names, one line per change, as plain text (rendered in a <pre>, so markup in
// a name or value stays text).
export function proposedChangeText(c: ProposedChange, tr: KnowledgeT = englishKnowledgeT): string {
  if (c.op === "retire") {
    const retire = tr("knowledge.ontology.change.retire", { kind: c.kind, name: c.target_name });
    // A class retired as a near duplicate (RFC GQ P7.9) names the class its rows go to.
    return c.merge_into
      ? `${retire}\n${tr("knowledge.ontology.change.mergeInto", { name: c.merge_into_name || c.merge_into })}`
      : retire;
  }
  const lines: string[] = [];
  if (c.name) lines.push(tr("knowledge.ontology.change.rename", { from: c.target_name, to: c.name }));
  if (c.parent)
    lines.push(tr("knowledge.ontology.change.move", { parent: c.parent_name || tr("knowledge.ontology.change.theSection") }));
  if (c.meaning) lines.push(tr("knowledge.ontology.change.meaning", { meaning: c.meaning }));
  if (c.sets_directives) {
    const ds = c.directives ?? [];
    lines.push(
      ds.length === 0 ? tr("knowledge.ontology.change.directivesNone") : tr("knowledge.ontology.change.directives"),
    );
    for (const d of ds)
      lines.push(`    @${d.name}${d.value ? " " + d.value : ""}`);
  }
  // A class edit filed from undeclared_field (RFC GQ P7.9) appends fields to the class.
  if (c.add_fields && c.add_fields.length > 0) {
    lines.push(tr("knowledge.ontology.change.addFields"));
    for (const f of c.add_fields) lines.push(`    ${f.name}: ${f.type}`);
  }
  return lines.join("\n");
}
