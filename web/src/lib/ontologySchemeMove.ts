import type { OntologySchemeMoveReport } from "../api";
import type { KnowledgeT } from "../i18n/knowledge";
import { ApiError } from "./apiError";
import { questionsPlanLines } from "./ontologyQuestions";
import type { OntologyPlanResult } from "./ontologyRetirePlan";
import { englishKnowledgeT } from "./ontologyText";

// Moving a scheme's concepts into a scheme document, or back inline, from the Ontology
// page (RFC GM P1.5 PR7). The page plans {op: move_scheme} first and the operator
// confirms against the plan; the move carries the plan's fingerprint and re-plans once
// on plan_stale (applyWithPlan). Pure, so the wording is tested without the page.

// schemeMoveConfirmText is what the operator reads before the move: the direction, how
// many concepts and chunks move, the plan's own notes (the server's sentences), and the
// competency questions the move would stop passing.
export function schemeMoveConfirmText(
  name: string,
  toDocument: boolean,
  plan: OntologyPlanResult,
  tr: KnowledgeT = englishKnowledgeT,
): string {
  const lines = [
    toDocument
      ? tr("knowledge.ontology.scheme.move.confirmToDocument", { name })
      : tr("knowledge.ontology.scheme.move.confirmInline", { name }),
  ];
  const ch = plan.changes[0];
  if (ch) {
    lines.push(
      tr("knowledge.ontology.scheme.move.counts", {
        concepts: String(ch.counts?.concepts?.n ?? 0),
        chunks: String(ch.counts?.chunks?.n ?? 0),
      }),
    );
    lines.push(...(ch.notes ?? []));
  }
  lines.push(...(plan.new_issues ?? []).map((i) => tr("knowledge.ontology.scheme.move.newIssue", { issue: i })));
  lines.push(...questionsPlanLines(plan.questions, tr));
  return lines.join("\n");
}

// schemeMoveResultText is the short account of an applied move shown on the scheme.
export function schemeMoveResultText(rep: OntologySchemeMoveReport, tr: KnowledgeT = englishKnowledgeT): string {
  const counts = { concepts: String(rep.concepts), chunks: String(rep.chunks) };
  const lines = [
    rep.to === "document"
      ? tr(
          rep.document_created ? "knowledge.ontology.scheme.move.doneNewDocument" : "knowledge.ontology.scheme.move.doneDocument",
          { ...counts, document: rep.to_document },
        )
      : tr("knowledge.ontology.scheme.move.doneInline", { ...counts, document: rep.from_document }),
  ];
  if (rep.release) lines.push(tr("knowledge.ontology.scheme.move.release", { seq: String(rep.release) }));
  lines.push(...(rep.notes ?? []));
  lines.push(...(rep.warnings ?? []).map((w) => tr("knowledge.ontology.scheme.move.warning", { warning: w })));
  return lines.join("\n");
}

// schemeMoveError is the error the page shows for a failed move: a refusal of the
// move reads as the server's own sentence (it names why: retired, target not empty, an
// open proposal, …), behind one translated lead; anything else keeps its message. The
// apply answers scheme_move_refused (409); the plan answers the same states as
// invalid_request (400 from the plan route, 422 from the move route).
export function schemeMoveError(e: unknown, tr: KnowledgeT = englishKnowledgeT): unknown {
  if (e instanceof ApiError && (e.code === "scheme_move_refused" || e.code === "invalid_request") && (e.detail ?? "") !== "") {
    return new Error(tr("knowledge.ontology.scheme.move.refused", { reason: e.detail ?? e.message }));
  }
  return e;
}
