import { useEffect, useMemo, useState } from "react";
import type { AcceptClassificationAnswer, BrowseScope, ClassifyAnswer, DocScope } from "../types";
import { useFormat } from "@loomcycle/i18n";
import { useExplorerData } from "../lib/dataLayer";
import { useExT } from "../i18n/text";
import {
  acceptSummary,
  canApply,
  classDisposition,
  classifyErrorText,
  formatShare,
  pendingClassification,
  resultLabel,
  summarizeStep,
} from "../lib/classify";

// Classification is the RFC FO classification surface of the document viewer,
// rendered between the toolbar and the chunk split:
//   - the Classify panel — opened from the toolbar, it first runs classify with
//     write=report (nothing written) and shows the answer; Apply then runs it
//     with write=propose and reloads the document.
//   - a Pending block whenever the root chunk's classification record waits for
//     an operator, with Accept (accept_classification).
// Every answer string (quotes, class and concept names, warnings) is rendered as
// a plain text node — never Markdown or HTML. Refusals show inline.
//
// The host keys this component by document, so its state never outlives one.
export interface ClassificationProps {
  documentId: string;
  scope: DocScope;
  browse?: BrowseScope;
  // The root chunk's fields (undefined until loaded) — the pending record's source.
  rootFields: unknown;
  // Non-zero while the panel is open; each change to a non-zero value (the
  // toolbar's Classify toggle) runs a fresh report. 0 = closed.
  requestKey: number;
  onClose: () => void;
  // Reloads the document after a write (Apply / Accept).
  onChanged: () => void;
}

export default function Classification({
  documentId,
  scope,
  browse,
  rootFields,
  requestKey,
  onClose,
  onChanged,
}: ClassificationProps) {
  const data = useExplorerData();
  const t = useExT();
  const [answer, setAnswer] = useState<ClassifyAnswer | null>(null);
  const [busy, setBusy] = useState(false);
  // Refusals are kept as they came and worded at render, in the current language.
  const [err, setErr] = useState<{ error: unknown } | null>(null);
  const [accepting, setAccepting] = useState(false);
  const [acceptErr, setAcceptErr] = useState<{ error: unknown } | null>(null);
  const [accepted, setAccepted] = useState<AcceptClassificationAnswer | null>(null);

  const pending = useMemo(
    () => (data.documentAcceptClassification ? pendingClassification(rootFields) : undefined),
    [data, rootFields],
  );

  // Each opening runs a report — nothing is written until Apply.
  useEffect(() => {
    if (requestKey === 0 || !data.documentClassify) return;
    let cancelled = false;
    setBusy(true);
    setErr(null);
    setAnswer(null);
    data
      .documentClassify(documentId, "report", scope, browse)
      .then((a) => !cancelled && setAnswer(a))
      .catch((e) => !cancelled && setErr({ error: e }))
      .finally(() => !cancelled && setBusy(false));
    return () => {
      cancelled = true;
    };
  }, [data, documentId, scope, browse, requestKey]);

  const apply = async () => {
    if (!data.documentClassify) return;
    setBusy(true);
    setErr(null);
    try {
      setAnswer(await data.documentClassify(documentId, "propose", scope, browse));
      onChanged();
    } catch (e) {
      setErr({ error: e });
    } finally {
      setBusy(false);
    }
  };

  const accept = async () => {
    if (!data.documentAcceptClassification) return;
    setAccepting(true);
    setAcceptErr(null);
    try {
      setAccepted(await data.documentAcceptClassification(documentId, scope, browse));
      onChanged();
    } catch (e) {
      setAcceptErr({ error: e });
    } finally {
      setAccepting(false);
    }
  };

  const open = requestKey > 0;
  if (!open && !pending && !accepted && !acceptErr) return null;
  const acceptedSummary = accepted ? acceptSummary(accepted, t) : undefined;

  return (
    <div className="doc-classify">
      {pending && (
        <div className="doc-classify-pending">
          <span className="doc-classify-label">{t("classify.pending")}</span>
          {pending.proposedType && (
            <span>{t.rich("classify.pendingClass", { type: <strong>{pending.proposedType}</strong> })}</span>
          )}
          {pending.proposedTags.length > 0 && (
            <span>
              {t.rich("classify.pendingTags", {
                tags: (
                  <>
                    {pending.proposedTags.map((tag) => (
                      <span className="chunk-tag" key={tag}>
                        {tag}
                      </span>
                    ))}
                  </>
                ),
              })}
            </span>
          )}
          {pending.statementCount > 0 && (
            <span>{t("classify.pendingStatements", { count: pending.statementCount })}</span>
          )}
          <button type="button" disabled={accepting} onClick={() => void accept()}>
            {accepting ? t("classify.accepting") : t("classify.accept")}
          </button>
        </div>
      )}
      {acceptErr && (
        <div className="doc-classify-err" role="alert">
          {classifyErrorText(acceptErr.error, t)}
          <button type="button" className="doc-classify-dismiss" onClick={() => setAcceptErr(null)} aria-label={t("classify.dismiss")}>
            ×
          </button>
        </div>
      )}
      {acceptedSummary && (
        <div className="doc-classify-notice" role="status">
          <span>{acceptedSummary.applied}</span>
          {acceptedSummary.notices.map((n, i) => (
            <span className="doc-classify-warn" key={i}>
              {n}
            </span>
          ))}
          <button type="button" className="doc-classify-dismiss" onClick={() => setAccepted(null)} aria-label={t("classify.dismiss")}>
            ×
          </button>
        </div>
      )}
      {open && (
        <div className="doc-classify-panel">
          <div className="doc-classify-head">
            <h4>{t("classify.heading")}</h4>
            {answer && <span className={`doc-classify-result ${answer.result}`}>{resultLabel(answer, t)}</span>}
            {answer?.write === "report" && <span className="doc-classify-hint">{t("classify.reportOnly")}</span>}
            <button type="button" className="doc-classify-dismiss" onClick={onClose} aria-label={t("classify.close")}>
              ×
            </button>
          </div>
          {!answer && !err && <p className="doc-classify-hint">{t("classify.classifying")}</p>}
          {err && (
            <p className="doc-classify-err" role="alert">
              {classifyErrorText(err.error, t)}
            </p>
          )}
          {answer && <ClassifyAnswerView answer={answer} />}
          {answer && canApply(answer) && (
            <div className="doc-classify-actions">
              <button
                type="button"
                disabled={busy}
                onClick={() => void apply()}
                title={t("classify.applyTitle")}
              >
                {busy ? t("classify.applying") : t("classify.apply")}
              </button>
            </div>
          )}
        </div>
      )}
    </div>
  );
}

export function ClassifyAnswerView({ answer }: { answer: ClassifyAnswer }) {
  const t = useExT();
  const { percent } = useFormat();
  const disposition = classDisposition(answer, t);
  const fields = Object.entries(answer.fields ?? {});
  const issuers = answer.issued_by ?? [];
  const concepts = answer.concepts ?? [];
  const steps = (answer.steps ?? []).map((s) => summarizeStep(s, t, percent));
  const written = answer.statements?.length ?? 0;
  return (
    <>
      <dl className="doc-classify-rows">
        {answer.class && (
          <>
            <dt>{t("classify.row.class")}</dt>
            <dd>
              <strong>{answer.class}</strong>
              {disposition && <span className="doc-classify-hint"> ({disposition})</span>}
            </dd>
          </>
        )}
        {answer.work_key && (
          <>
            <dt>{t("classify.row.workKey")}</dt>
            <dd className="doc-classify-mono">{answer.work_key}</dd>
          </>
        )}
        {fields.length > 0 && (
          <>
            <dt>{t("classify.row.fields")}</dt>
            <dd className="doc-classify-mono">
              {fields.map(([k, v]) => `${k}=${typeof v === "string" ? v : JSON.stringify(v)}`).join(" · ")}
            </dd>
          </>
        )}
        {issuers.length > 0 && (
          <>
            <dt>{t("classify.row.issuedBy")}</dt>
            <dd>
              {issuers.map((iss, i) => (
                <span className="doc-classify-item" key={`${iss.instance}-${i}`} title={iss.quote}>
                  {iss.instance}
                  {iss.quote && <span className="doc-classify-hint"> {t("classify.quote", { quote: iss.quote })}</span>}
                </span>
              ))}
            </dd>
          </>
        )}
        {concepts.length > 0 && (
          <>
            <dt>{t("classify.row.concepts")}</dt>
            <dd>
              {concepts.map((c) => (
                <span className="doc-classify-item" key={c.tag} title={c.tag}>
                  {c.concept}
                  <span className="doc-classify-hint"> {formatShare(c.share, percent)}</span>
                </span>
              ))}
            </dd>
          </>
        )}
        {written > 0 && (
          <>
            <dt>{t("classify.row.statements")}</dt>
            <dd>
              {t("classify.written", { count: written })}
              {answer.statements!.some((s) => s.status === "proposed") && (
                <span className="doc-classify-hint"> {t("classify.proposedWait")}</span>
              )}
            </dd>
          </>
        )}
      </dl>
      {steps.length > 0 && (
        <ol className="doc-classify-steps">
          {steps.map((s, i) => (
            <li key={`${s.label}-${i}`}>
              <span className="doc-classify-step">{s.label}</span>
              {s.method && <span className="doc-classify-hint"> [{s.method}]</span>}
              {s.chosen ? (
                <>
                  {" "}→ <strong>{s.chosen}</strong>
                </>
              ) : (
                <span className="doc-classify-hint"> {t("classify.noChoice")}</span>
              )}
              {s.neighbours != null && (
                <span className="doc-classify-hint"> · {t("classify.neighbours", { count: s.neighbours })}</span>
              )}
              {s.reason && <span className="doc-classify-hint"> — {s.reason}</span>}
              {s.candidates.length > 0 && (
                <details className="doc-classify-candidates">
                  <summary>{t("classify.candidates", { count: s.candidates.length })}</summary>
                  <ul>
                    {s.candidates.map((c, j) => (
                      <li key={`${c.class}-${j}`}>
                        <strong>{c.class}</strong>
                        {c.detail && <span className="doc-classify-hint"> {c.detail}</span>}
                      </li>
                    ))}
                  </ul>
                </details>
              )}
            </li>
          ))}
        </ol>
      )}
      {answer.warnings && answer.warnings.length > 0 && (
        <ul className="doc-classify-warnings">
          {answer.warnings.map((w, i) => (
            <li className="doc-classify-warn" key={i}>
              {w}
            </li>
          ))}
        </ul>
      )}
    </>
  );
}
