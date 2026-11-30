// The Ontology page's console for kb/ontologist's proposals (RFC GQ P6.8): what a
// class or relation add proposal filed with structured data shows the operator, and
// the tenant's signals it answers. Pure functions, so the page renders and the tests
// read one wording.

import type { OntologyProposal, OntologyResponse, OntologySignals, ProposedEntry } from "../api";
import type { OntologyPlanResult } from "./ontologyRetirePlan";

const SIGNAL_LABELS: Record<string, string> = {
  undeclared_type: "type in use that no class declares",
  undeclared_kind: "relation kind in use that no relation declares",
  invalid_ends: "statements whose ends the kind does not admit",
};

// entrySignalLabel names the building signal a proposal answers; "" for none.
export function entrySignalLabel(signal?: string): string {
  if (!signal) return "";
  return SIGNAL_LABELS[signal] ?? signal;
}

export interface ProposalCounts {
  rows: number;
  /** Documents holding the rows; absent for a relation kind. */
  documents?: number;
  tenant: number;
  other: number;
}

// proposalCounts finds the counts of the name a proposal would declare in the tenant's
// signals: a class's type over every population, a relation's kind. null when the
// signals were not read or do not list the name (it is declared, below the cut, or used
// only in scopes the page does not name).
export function proposalCounts(p: OntologyProposal, signals?: OntologySignals): ProposalCounts | null {
  if (!signals) return null;
  const relation = p.entry ? p.entry.kind === "relation" : p.section === "relations";
  if (relation) {
    const k = signals.undeclared_kinds.find((s) => s.kind === p.name);
    return k ? { rows: k.n, tenant: k.tenant_scope, other: k.other_scopes } : null;
  }
  const name = p.name.trim().toLowerCase();
  const types = signals.undeclared_types.filter((s) => s.type.trim().toLowerCase() === name);
  if (types.length === 0) return null;
  return types.reduce<ProposalCounts>(
    (c, s) => ({
      rows: c.rows + s.n,
      // A document's populations overlap in documents: the largest is a lower bound.
      documents: Math.max(c.documents ?? 0, s.documents),
      tenant: c.tenant + s.tenant_scope,
      other: c.other + s.other_scopes,
    }),
    { rows: 0, documents: 0, tenant: 0, other: 0 },
  );
}

const plural = (n: number, one: string, many: string) => `${n} ${n === 1 ? one : many}`;

// proposalCountsText is the counts as one line.
export function proposalCountsText(c: ProposalCounts): string {
  const head =
    c.documents === undefined
      ? plural(c.rows, "statement", "statements")
      : `${plural(c.rows, "row", "rows")} in ${plural(c.documents, "document", "documents")}`;
  return `${head} · ${c.tenant} in the tenant scope, ${c.other} in other scopes`;
}

// entryDirectiveLines is the proposed directives as the document would carry them.
export function entryDirectiveLines(e: ProposedEntry): string[] {
  return (e.directives ?? []).map((d) => (d.value ? `@${d.name} ${d.value}` : `@${d.name}`));
}

// entryEvidence is the quotes shown: at most five, as filing allows.
export function entryEvidence(e: ProposedEntry): NonNullable<ProposedEntry["evidence"]> {
  return (e.evidence ?? []).slice(0, 5);
}

const countName = (k: string) => k.replace(/_/g, " ");

// entryPlanText is the plan as filed: its risk and the tenant-scope rows that would
// become declared.
export function entryPlanText(plan: NonNullable<ProposedEntry["plan"]>): string {
  const declared = Object.entries(plan.would_declare ?? {})
    .filter(([, n]) => n > 0)
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([k, n]) => `${countName(k)} ${n}`);
  return `risk ${plan.risk || "none"} · ${
    declared.length > 0 ? `would become declared: ${declared.join(", ")}` : "nothing stored would become declared"
  } (tenant scope, when filed)`;
}

// replanText is a live plan of the proposal: the risk of its change and what it counts
// across every scope.
export function replanText(plan: OntologyPlanResult): string {
  const ch = plan.changes[0];
  if (!ch) return "The plan lists no change.";
  const counts = Object.entries(ch.counts)
    .filter(([, c]) => c.n > 0)
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([k, c]) => `${countName(k)} ${c.n} (${c.tenant_scope} tenant, ${c.other_scopes ?? 0} other)`);
  const parts = [`risk ${ch.risk}`, counts.length > 0 ? `would become declared: ${counts.join(", ")}` : "nothing stored would become declared"];
  if (!plan.complete) parts.push(`not every scope counted (${plan.scopes_skipped ?? 0} skipped)`);
  return parts.join(" · ");
}

// filedByHref opens the run that filed a proposal.
export function filedByHref(runId: string): string {
  return `/agents?run=${encodeURIComponent(runId)}`;
}

// evidenceHref opens a quote's chunk in the tenant-scope document viewer.
export function evidenceHref(documentId: string, chunkId: string): string {
  return `/documents/${encodeURIComponent(documentId)}?scope=tenant&chunk=${encodeURIComponent(chunkId)}`;
}

// kbOntologistReportHref stages kb/ontologist in report mode in the run terminal: a
// LINK, as memory/ontologist's is, so the operator sees the agent and its input first.
// Report mode calls no model and writes nothing.
export function kbOntologistReportHref(): string {
  return `/run?agent=${encodeURIComponent("kb/ontologist")}&prompt=${encodeURIComponent('{"mode": "report"}')}`;
}

// keepSignals carries the signals of the last GET across an action's answer: the
// writing routes do not read them (a walk of every scope per click), so their answer
// has none. The Health tab says they were counted when the page was read.
export function keepSignals(prev: OntologyResponse | null, next: OntologyResponse): OntologyResponse {
  if (next.signals || !prev?.signals) return next;
  return { ...next, signals: prev.signals };
}
