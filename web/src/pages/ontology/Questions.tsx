import { useState } from "react";
import { Link } from "react-router-dom";
import ErrorNotice from "../../components/ErrorNotice";
import { useKnowledgeT } from "../../i18n/knowledge";
import {
  type OntologyDeclaredQuestion,
  type OntologyQuestionResult,
  type OntologyQuestionsCompare,
  type OntologyQuestionsRun,
  type OntologyResponse,
  runOntologyQuestions,
} from "../../api";
import { ontologyEditHref } from "../../lib/ontologyEditHref";
import { questionResultLabel } from "../../lib/ontologyQuestions";

// The ontology's competency questions (RFC GQ P7.6): the Questions tab, and the run
// shown in a plan (what a change would take out of force) and after a write (what
// stopped passing). Questions are the operator's: a member's read carries none, and
// the tab is not offered.
//
// The server returns no document titles (a title is a document's content, and the run
// leaves the ontology's own documents out of the search), so a source is its document
// id, linked to the document as every tenant-scope document is.

function ResultMark({ result }: { result: string }) {
  const t = useKnowledgeT();
  return (
    <span className={`console-mark${result === "pass" ? "" : " console-mark-warn"}`} data-result={result}>
      {questionResultLabel(result, t)}
    </span>
  );
}

function DocLink({ id }: { id: string }) {
  return (
    <Link to={ontologyEditHref(id)}>
      <code>{id}</code>
    </Link>
  );
}

// groupQuestions keeps the document order and starts a new group whenever a
// question's group headings differ from the one before it.
function groupQuestions<T extends { groups?: string[] }>(qs: T[]): { key: string; groups: string[]; items: T[] }[] {
  const out: { key: string; groups: string[]; items: T[] }[] = [];
  for (const q of qs) {
    const groups = q.groups ?? [];
    const key = groups.join("\u0000");
    const last = out[out.length - 1];
    if (last && last.key === key) last.items.push(q);
    else out.push({ key, groups, items: [q] });
  }
  return out;
}

// RunSummary is a run's counts and every reason it is not the whole answer.
function RunSummary({ run }: { run: OntologyQuestionsRun }) {
  const t = useKnowledgeT();
  return (
    <div className="ontology-questions-summary" role="status">
      <p>
        {t("knowledge.ontology.questions.summary", {
          ran: run.ran,
          pass: run.pass,
          fail: run.fail,
          unresolved: run.unresolved,
          notRun: run.not_run,
          top: run.top_documents,
        })}
      </p>
      {run.unavailable && (
        <p className="ontology-warn">{t("knowledge.ontology.questions.unavailable", { reason: run.unavailable })}</p>
      )}
      {!run.complete && <p className="ontology-warn">{t("knowledge.ontology.questions.incomplete")}</p>}
      {run.note && <p className="settings-muted">{run.note}</p>}
      {(run.issues ?? []).map((i) => (
        <p className="ontology-warn" key={i}>
          {i}
        </p>
      ))}
    </div>
  );
}

// QuestionRow is one declared question, with its run's verdict and each source's
// place among the results when a run has been made.
function QuestionRow({ q, res }: { q: OntologyDeclaredQuestion; res?: OntologyQuestionResult }) {
  const t = useKnowledgeT();
  const declared = q.sources ?? [];
  const ran = res?.sources ?? [];
  return (
    <li className="ontology-question" data-chunk={q.chunk_id}>
      <div>
        {res && <ResultMark result={res.result} />} <strong>{q.question}</strong>
      </div>
      {declared.length === 0 && ran.length === 0 ? (
        <div className="settings-muted">{t("knowledge.ontology.questions.noSources")}</div>
      ) : (
        <ul className="ontology-question-sources">
          {(ran.length > 0 ? ran : declared).map((s, i) => {
            const r = ran.length > 0 ? ran[i] : undefined;
            return (
              <li key={`${s.form}-${s.value}-${i}`}>
                <code>{s.form}</code> <code>{s.value}</code>
                {r?.document_id && (
                  <>
                    {" → "}
                    <DocLink id={r.document_id} />
                  </>
                )}
                {r && res?.result !== "not_run" && !r.issue && (
                  <span className="settings-muted">
                    {" "}
                    {r.rank
                      ? t("knowledge.ontology.questions.source.rank", { rank: r.rank })
                      : t("knowledge.ontology.questions.source.notReturned")}
                  </span>
                )}
                {r?.issue && (
                  <span className="ontology-warn"> {t("knowledge.ontology.questions.source.issue", { issue: r.issue })}</span>
                )}
                {r?.out_of_force && (
                  <span className="console-mark console-mark-warn"> {t("knowledge.ontology.questions.outOfForce")}</span>
                )}
              </li>
            );
          })}
        </ul>
      )}
      {(q.issues ?? []).map((i) => (
        <div className="ontology-warn" key={i}>
          {i}
        </div>
      ))}
    </li>
  );
}

// OntologyQuestionsTab lists the declared questions by their group headings, with
// the section's own issues, and runs them on request: a plan with no changes and
// run_questions, which writes nothing.
export default function OntologyQuestionsTab({ state }: { state: OntologyResponse }) {
  const t = useKnowledgeT();
  const [run, setRun] = useState<OntologyQuestionsRun | null>(null);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<unknown>(null);
  const questions = state.questions ?? [];
  const byChunk = new Map((run?.questions ?? []).map((r) => [r.chunk_id, r]));

  const runNow = async () => {
    if (busy) return;
    setBusy(true);
    try {
      const plan = await runOntologyQuestions();
      setRun(plan.questions ?? null);
      setErr(null);
    } catch (e) {
      setErr(e);
    } finally {
      setBusy(false);
    }
  };

  return (
    <>
      <p className="settings-help">{t("knowledge.ontology.questions.help")}</p>
      {(state.question_issues ?? []).length > 0 && (
        <>
          <div className="console-section-label">{t("knowledge.ontology.questions.sectionIssues")}</div>
          <ul className="onto-warnings">
            {(state.question_issues ?? []).map((i) => (
              <li key={i} className="ontology-warn">
                {i}
              </li>
            ))}
          </ul>
        </>
      )}
      <div className="settings-row-actions">
        <button type="button" disabled={busy || questions.length === 0} onClick={() => void runNow()}>
          {busy ? t("knowledge.ontology.questions.running") : t("knowledge.ontology.questions.run")}
        </button>{" "}
        <span className="settings-muted">{t("knowledge.ontology.questions.runHelp")}</span>
      </div>
      {err !== null && <ErrorNotice error={err} />}
      {run && <RunSummary run={run} />}
      {questions.length === 0 ? (
        <p className="settings-muted">{t("knowledge.ontology.questions.none")}</p>
      ) : (
        groupQuestions(questions).map((g, gi) => (
          <div key={`${g.key}-${gi}`} className="ontology-question-group">
            <div className="console-section-label">
              {g.groups.length > 0 ? g.groups.join(" › ") : t("knowledge.ontology.questions.ungrouped")}
            </div>
            <ul className="ontology-questions">
              {g.items.map((q, i) => (
                <QuestionRow key={q.chunk_id || `${q.question}-${i}`} q={q} res={q.chunk_id ? byChunk.get(q.chunk_id) : undefined} />
              ))}
            </ul>
          </div>
        ))
      )}
    </>
  );
}

// QuestionsPlanView is a plan's run of the questions: which of them rest on what the
// plan changes (out of force) and which of those would stop passing (would_fail,
// highlighted). The plan wrote nothing.
export function QuestionsPlanView({ run }: { run: OntologyQuestionsRun }) {
  const t = useKnowledgeT();
  const touched = (run.questions ?? []).filter((q) => q.out_of_force || q.would_fail);
  const failing = touched.filter((q) => q.would_fail).length;
  return (
    <div className="ontology-questions-plan" role="region" aria-label={t("knowledge.ontology.questions.plan.aria")}>
      <div className="console-section-label">{t("knowledge.ontology.questions.plan.title")}</div>
      <RunSummary run={run} />
      {touched.length === 0 ? (
        <p className="settings-muted">{t("knowledge.ontology.questions.plan.none")}</p>
      ) : (
        <>
          {failing > 0 && (
            <p className="ontology-warn" role="alert">
              {t("knowledge.ontology.questions.plan.wouldFail", { count: failing })}
            </p>
          )}
          <ul className="ontology-questions">
            {touched.map((q) => (
              <li key={q.chunk_id} className={q.would_fail ? "ontology-question ontology-warn" : "ontology-question"} data-would-fail={q.would_fail ? "true" : undefined}>
                <ResultMark result={q.result} /> {q.question}{" "}
                <span className="console-mark console-mark-warn">
                  {q.would_fail ? t("knowledge.ontology.questions.plan.wouldFailMark") : t("knowledge.ontology.questions.outOfForce")}
                </span>
              </li>
            ))}
          </ul>
        </>
      )}
    </div>
  );
}

// QuestionsCompareView is the questions run before and after an accept or a rollback:
// the ones that stopped passing, and why the run after is missing when it is.
export function QuestionsCompareView({ compare, onClose }: { compare: OntologyQuestionsCompare; onClose?: () => void }) {
  const t = useKnowledgeT();
  const stopped = compare.stopped_passing ?? [];
  return (
    <div className="ontology-questions-compare" role="region" aria-label={t("knowledge.ontology.questions.compare.aria")}>
      <div className="console-section-label">
        {t("knowledge.ontology.questions.compare.title")}{" "}
        {onClose && (
          <button type="button" className="ghost-btn" onClick={onClose}>
            {t("knowledge.ontology.releases.close")}
          </button>
        )}
      </div>
      <p className="settings-muted">
        {compare.after
          ? t("knowledge.ontology.questions.compare.counts", { before: compare.before.pass, after: compare.after.pass })
          : t("knowledge.ontology.questions.compare.beforeOnly", { before: compare.before.pass })}
      </p>
      {compare.unavailable && (
        <p className="ontology-warn">{t("knowledge.ontology.questions.compare.afterUnavailable", { reason: compare.unavailable })}</p>
      )}
      {compare.note && <p className="settings-muted">{compare.note}</p>}
      {stopped.length === 0 ? (
        compare.after && <p className="settings-flash">{t("knowledge.ontology.questions.compare.noneStopped")}</p>
      ) : (
        <>
          <p className="ontology-warn" role="alert">
            {t("knowledge.ontology.questions.compare.stopped", { count: stopped.length })}
          </p>
          <ul className="ontology-questions">
            {stopped.map((q) => (
              <li key={q.chunk_id} className="ontology-question">
                <ResultMark result={q.result} /> {q.question}
              </li>
            ))}
          </ul>
        </>
      )}
    </div>
  );
}
