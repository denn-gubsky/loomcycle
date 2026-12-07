// Wording a run of the ontology's competency questions (RFC GQ P7.6) where the page
// shows it as text: a question's verdict, and the lines a plan's run adds to the
// retire and change-accept confirmations. Pure so it is tested without rendering.

import type { OntologyQuestionsRun } from "../api";
import type { KnowledgeT } from "../i18n/knowledge";
import { englishKnowledgeT } from "./ontologyText";

// questionResultLabel is a question's verdict as the page words it; an unknown one (a
// newer server's) is shown as sent.
export function questionResultLabel(r: string, t: KnowledgeT = englishKnowledgeT): string {
  switch (r) {
    case "pass":
      return t("knowledge.ontology.questions.result.pass");
    case "fail":
      return t("knowledge.ontology.questions.result.fail");
    case "unresolved":
      return t("knowledge.ontology.questions.result.unresolved");
    case "not_run":
      return t("knowledge.ontology.questions.result.notRun");
    case "absent":
      return t("knowledge.ontology.questions.result.absent");
    default:
      return r;
  }
}

// questionsPlanLines is a plan's run of the questions as lines of a confirmation (the
// retire and the change accept confirm with window.confirm): how many questions rest on
// the change, each one that would stop passing, and why the run is not whole when it
// is not. Empty when the plan ran no questions.
export function questionsPlanLines(run: OntologyQuestionsRun | undefined, t: KnowledgeT = englishKnowledgeT): string[] {
  if (!run) return [];
  const lines: string[] = [];
  const touched = (run.questions ?? []).filter((q) => q.out_of_force || q.would_fail);
  if (touched.length > 0) lines.push(t("knowledge.ontology.questions.plan.confirmOutOfForce", { count: touched.length }));
  for (const q of touched) {
    if (q.would_fail) lines.push(t("knowledge.ontology.questions.plan.confirmWouldFail", { question: q.question }));
  }
  if (run.unavailable) lines.push(t("knowledge.ontology.questions.unavailable", { reason: run.unavailable }));
  else if (!run.complete) lines.push(t("knowledge.ontology.questions.incomplete"));
  return lines;
}
