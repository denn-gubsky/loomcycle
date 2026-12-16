import type { OntologyJobStatus } from "../api";
import type { KnowledgeT } from "../i18n/knowledge";
import { englishKnowledgeT } from "./ontologyText";

// The ontology page's job panel (RFC GQ P5.6): how a class rename or concept re-tag
// job reads while it carries a change through the tenant's stored rows. Pure, so the
// wording an operator decides from is tested without mounting the page.

/** A job that has more work to do: the panel offers to resume it. */
export function jobUnfinished(job: OntologyJobStatus): boolean {
  return job.state === "pending" || job.state === "running" || job.state === "blocked";
}

/** What the job carries, e.g. "Class rename: Bulletin → Circular". A re-tag names each
 *  old tag with its new one. */
export function jobTitle(job: OntologyJobStatus, tr: KnowledgeT = englishKnowledgeT): string {
  if (job.kind === "concept_retag") {
    const tags = job.to_tags ?? [];
    const moves = job.from.map((f, i) => `${f} → ${tags[i] ?? "?"}`);
    return tr("knowledge.ontology.job.retag", { moves: moves.join(", ") });
  }
  if (job.kind === "class_rename") {
    return tr("knowledge.ontology.job.rename", { from: job.from.join(" / "), to: job.to });
  }
  if (job.kind === "placements") {
    // A scheme accepted from a draft (RFC HU P6): from is the draft, to the lens.
    return tr("knowledge.ontology.job.placements", { lens: job.to });
  }
  return `${job.kind}: ${job.from.join(", ")} → ${job.to}`;
}

/** The job's state, in the operator's words. */
export function jobStateLabel(state: string, tr: KnowledgeT = englishKnowledgeT): string {
  switch (state) {
    case "pending":
      return tr("knowledge.ontology.job.state.pending");
    case "running":
      return tr("knowledge.ontology.job.state.running");
    case "blocked":
      return tr("knowledge.ontology.job.state.blocked");
    case "done":
      return tr("knowledge.ontology.job.state.done");
    case "abandoned":
      return tr("knowledge.ontology.job.state.abandoned");
    case "failed":
      return tr("knowledge.ontology.job.state.failed");
    default:
      return state || tr("knowledge.ontology.job.state.unknown");
  }
}

/** Where an unfinished job is, e.g. "step chunks_type in the tenant scope · 1 of 3
 *  scopes done · 12 rows left in this scope". A finished job says how many scopes it
 *  walked; any figure the server did not give is left out. */
export function jobProgress(job: OntologyJobStatus, tr: KnowledgeT = englishKnowledgeT): string {
  if (job.kind === "placements") return placementsProgress(job, tr);
  const parts: string[] = [];
  const done = job.scopes_done ?? 0;
  if (!jobUnfinished(job)) {
    if (job.state === "done" && job.scopes_total)
      parts.push(tr("knowledge.ontology.job.walked", { count: job.scopes_total }));
  } else {
    if (job.step)
      parts.push(
        job.scope
          ? tr("knowledge.ontology.job.stepIn", { step: job.step, scope: job.scope })
          : tr("knowledge.ontology.job.step", { step: job.step }),
      );
    if (job.scopes_total) parts.push(tr("knowledge.ontology.job.scopesDone", { done, total: job.scopes_total }));
    if (job.remaining > 0) parts.push(tr("knowledge.ontology.job.left", { count: job.remaining }));
  }
  const moved = Object.values(job.done ?? {}).reduce((a, b) => a + b, 0);
  if (moved > 0) parts.push(tr("knowledge.ontology.job.rewritten", { count: moved }));
  return parts.join(" · ");
}

/** A placements job's figures: the proposals it filed and the members it left unplaced
 *  (below the margin, nearer another concept, at a level with no threshold, or with no
 *  vector). A member already placed, proposed or rejected is neither. */
function placementsProgress(job: OntologyJobStatus, tr: KnowledgeT): string {
  const d = job.done ?? {};
  const unplaced =
    (d.below_margin ?? 0) + (d.not_nearest ?? 0) + (d.level_off ?? 0) + (d.skipped_no_vector ?? 0);
  const parts = [tr("knowledge.ontology.job.filed", { count: d.filed ?? 0 })];
  if (unplaced > 0) parts.push(tr("knowledge.ontology.job.unplaced", { count: unplaced }));
  return parts.join(" · ");
}
