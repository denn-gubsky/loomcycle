import { useState } from "react";
import { mergeSubjects, type MergeSubjectsResult, type Principal } from "../api";
import ErrorNotice from "./ErrorNotice";
import { useKnowledgeT, type KnowledgeT } from "../i18n/knowledge";

// SubjectMergePanel is the operator's "merge into another subject" action on a
// tenant document's page. The server decides whether the open document is a
// subject at all (and refuses `not_a_subject` otherwise), so the panel does not
// re-derive it; it is offered only where a merge can be asked for — a tenant
// document, to an operator.

/** Whether p may be offered a merge of a document in scope: an admin or a
 *  tenant operator, on a tenant-scope document. The server checks again. */
export function canMergeSubjects(p: Principal | null | undefined, scope: string): boolean {
  if (scope !== "tenant" || !p) return false;
  return p.is_admin || p.scopes.includes("substrate:tenant");
}

/** The sentence a finished merge reports, in the page's language when t is
 *  given (English otherwise, as the tests read it). */
export function mergeSummary(r: MergeSubjectsResult, t?: KnowledgeT): string {
  if (t) {
    const parts = [
      t("knowledge.subjectMerge.result.merged", { duplicate: r.duplicate.natural_key, survivor: r.survivor.natural_key }),
      t("knowledge.subjectMerge.result.facts", { count: r.facts_moved }),
      t("knowledge.subjectMerge.result.repointed", { count: r.statements_repointed }),
    ];
    if (r.statements_retired > 0) parts.push(t("knowledge.subjectMerge.result.retired", { count: r.statements_retired }));
    if (r.statements_left > 0) parts.push(t("knowledge.subjectMerge.result.left", { count: r.statements_left }));
    return parts.join(", ") + ".";
  }
  const parts = [
    `Merged ${r.duplicate.natural_key} into ${r.survivor.natural_key}`,
    `${r.facts_moved} fact${r.facts_moved === 1 ? "" : "s"} moved`,
    `${r.statements_repointed} statement${r.statements_repointed === 1 ? "" : "s"} re-pointed`,
  ];
  if (r.statements_retired > 0) parts.push(`${r.statements_retired} retired`);
  if (r.statements_left > 0) parts.push(`${r.statements_left} left for the links agent`);
  return parts.join(", ") + ".";
}

export default function SubjectMergePanel({
  documentId,
  tenant,
  onMerged,
}: {
  documentId: string;
  tenant?: string;
  onMerged?: (r: MergeSubjectsResult) => void;
}) {
  const t = useKnowledgeT();
  const [survivor, setSurvivor] = useState("");
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState<MergeSubjectsResult | null>(null);
  const [error, setError] = useState<unknown>(null);

  async function merge() {
    const target = survivor.trim();
    if (!target) return;
    // A merge re-points every statement about this subject, tenant-wide, and
    // no other call undoes it: ask once more.
    if (!window.confirm(t("knowledge.subjectMerge.confirm", { target }))) {
      return;
    }
    setBusy(true);
    setError(null);
    try {
      const r = await mergeSubjects(documentId, target, tenant);
      setResult(r);
      onMerged?.(r);
    } catch (e) {
      setError(e);
    } finally {
      setBusy(false);
    }
  }

  return (
    <details className="subject-merge">
      <summary>{t("knowledge.subjectMerge.summary")}</summary>
      <p className="settings-muted">{t("knowledge.subjectMerge.help")}</p>
      <div className="subject-merge-row">
        <input
          type="text"
          value={survivor}
          placeholder={t("knowledge.subjectMerge.placeholder")}
          onChange={(e) => setSurvivor(e.target.value)}
          disabled={busy || result !== null}
        />
        <button type="button" onClick={merge} disabled={busy || result !== null || survivor.trim() === ""}>
          {busy ? t("knowledge.subjectMerge.merging") : t("knowledge.subjectMerge.merge")}
        </button>
      </div>
      {result && (
        <div className="subject-merge-result" role="status">
          {mergeSummary(result, t)}
          {result.not_announced && <div className="settings-muted">{t("knowledge.subjectMerge.notAnnounced", { reason: result.not_announced })}</div>}
        </div>
      )}
      <ErrorNotice error={error} />
    </details>
  );
}
