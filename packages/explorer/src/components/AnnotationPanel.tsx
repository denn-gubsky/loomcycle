import { useState } from "react";
import { useFormat } from "@loomcycle/i18n";
import type { Annotation, AnnotationLevel } from "../types";
import {
  ABSTRACT_MAX_CHARS,
  BRIEF_MAX_CHARS,
  annotationDraftMessage,
  annotationText,
  codePoints,
  writtenAtLabel,
  writtenByMessage,
} from "../lib/annotation";
import { useExT } from "../i18n/text";

// LEVEL_KEY names each annotation level in the catalog.
const LEVEL_KEY = {
  branch: "annotation.level.branch",
  document: "annotation.level.document",
  path: "annotation.level.path",
  scheme: "annotation.level.scheme",
  concept: "annotation.level.concept",
  class: "annotation.level.class",
} as const satisfies Record<AnnotationLevel, string>;

// AnnotationBrief is the one-line brief shown under a title. A stale record is
// still shown, with a muted marker, so the reader can weigh it.
export function AnnotationBrief({ record }: { record?: Annotation }) {
  const t = useExT();
  if (!record) return null;
  return (
    <p className="annotation-brief" title={t("annotation.briefTitle")}>
      {record.brief}
      {record.stale && <StaleBadge />}
    </p>
  );
}

function StaleBadge() {
  const t = useExT();
  return (
    <span className="annotation-badge annotation-stale" title={t("annotation.staleTitle")}>
      {t("annotation.stale")}
    </span>
  );
}

export interface AnnotationPanelProps {
  // The records of one chunk, ordered branch → document → path. Empty → the
  // panel draws only for a reader who can write or regenerate one.
  records: Annotation[];
  // newLevel is the level a hand-written annotation takes when there is none.
  newLevel: AnnotationLevel;
  // onSave writes an edit (always as a manual record); absent → no Edit.
  onSave?: (level: AnnotationLevel, brief: string, abstract: string) => Promise<void>;
  // onRegenerate asks the host to have the annotation rewritten; absent → no
  // Regenerate.
  onRegenerate?: (level: AnnotationLevel) => Promise<void>;
  // Starts expanded (tests and a host that wants the abstract open).
  defaultOpen?: boolean;
}

// AnnotationPanel shows a chunk's abstract and its provenance — level, language,
// model, when and by whom it was written, whether a person wrote it, whether it
// is stale — collapsed under one summary line. The abstract is rendered as plain
// text: it is model output, never markup.
export default function AnnotationPanel({
  records,
  newLevel,
  onSave,
  onRegenerate,
  defaultOpen,
}: AnnotationPanelProps) {
  const t = useExT();
  const f = useFormat();
  const [open, setOpen] = useState(!!defaultOpen);
  const [editing, setEditing] = useState<AnnotationLevel | null>(null);
  // The record being regenerated: every button waits, only its own says so.
  const [busyLevel, setBusyLevel] = useState<AnnotationLevel | null>(null);
  const busy = busyLevel !== null;
  const [err, setErr] = useState<string | null>(null);

  if (records.length === 0 && !onSave && !onRegenerate) return null;

  const regenerate = async (level: AnnotationLevel) => {
    if (!onRegenerate) return;
    setBusyLevel(level);
    setErr(null);
    try {
      await onRegenerate(level);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusyLevel(null);
    }
  };

  // A level the catalog does not know is shown as the runtime sent it.
  const levelName = (level: AnnotationLevel) => (LEVEL_KEY[level] ? t(LEVEL_KEY[level]) : level);
  const writtenBy = (by: string) => {
    const m = writtenByMessage(by);
    return m && annotationText(m, t);
  };

  const anyStale = records.some((r) => r.stale);
  const anyManual = records.some((r) => r.manual);

  return (
    <details
      className="annotation-panel"
      open={open || editing !== null}
      onToggle={(e) => setOpen(e.currentTarget.open)}
    >
      <summary>
        <span className="annotation-title">{t("annotation.title")}</span>
        {records.length === 0 ? (
          <span className="annotation-none">{t("annotation.none")}</span>
        ) : (
          records.map((r) => (
            <span className="annotation-badge" key={r.level}>
              {levelName(r.level)}
            </span>
          ))
        )}
        {anyManual && (
          <span className="annotation-badge annotation-manual" title={t("annotation.manualTitle")}>
            {t("annotation.manual")}
          </span>
        )}
        {anyStale && <StaleBadge />}
      </summary>
      {records.map((r) =>
        editing === r.level ? (
          <AnnotationEditor
            key={r.level}
            level={r.level}
            brief={r.brief}
            abstract={r.abstract}
            onCancel={() => setEditing(null)}
            onSave={async (b, a) => {
              await onSave!(r.level, b, a);
              setEditing(null);
            }}
          />
        ) : (
          <div className="annotation-record" key={r.level}>
            {records.length > 1 && <p className="annotation-brief">{r.brief}</p>}
            {r.abstract && <p className="annotation-abstract">{r.abstract}</p>}
            <dl className="annotation-meta">
              <dt>{t("annotation.meta.level")}</dt>
              <dd>{levelName(r.level)}</dd>
              {r.language && (
                <>
                  <dt>{t("annotation.meta.language")}</dt>
                  <dd>{r.language}</dd>
                </>
              )}
              {r.model && (
                <>
                  <dt>{t("annotation.meta.model")}</dt>
                  <dd>{r.model}</dd>
                </>
              )}
              {r.written_at && (
                <>
                  <dt>{t("annotation.meta.written")}</dt>
                  <dd title={r.written_at}>{writtenAtLabel(r.written_at, (ms) => f.dateTime(ms))}</dd>
                </>
              )}
              {r.written_by && (
                <>
                  <dt>{t("annotation.meta.by")}</dt>
                  <dd>{writtenBy(r.written_by)}</dd>
                </>
              )}
              {r.manual && (
                <>
                  <dt>{t("annotation.meta.source")}</dt>
                  <dd>{t("annotation.byHand")}</dd>
                </>
              )}
              {r.stale && (
                <>
                  <dt>{t("annotation.meta.state")}</dt>
                  <dd>{t("annotation.staleState")}</dd>
                </>
              )}
            </dl>
            {(onSave || onRegenerate) && (
              <div className="annotation-actions">
                {onSave && (
                  <button type="button" disabled={busy} onClick={() => setEditing(r.level)}>
                    {t("annotation.edit")}
                  </button>
                )}
                {/* The annotation pass never rewrites a person's text, so a
                    Regenerate of one would change nothing: edit it instead. */}
                {onRegenerate && !r.manual && (
                  <button
                    type="button"
                    disabled={busy}
                    onClick={() => void regenerate(r.level)}
                    title={t("annotation.regenerateTitle")}
                  >
                    {busyLevel === r.level ? t("annotation.regenerating") : t("annotation.regenerate")}
                  </button>
                )}
              </div>
            )}
          </div>
        ),
      )}
      {records.length === 0 &&
        (editing !== null && onSave ? (
          <AnnotationEditor
            level={editing}
            brief=""
            abstract=""
            onCancel={() => setEditing(null)}
            onSave={async (b, a) => {
              await onSave(editing, b, a);
              setEditing(null);
            }}
          />
        ) : (
          <div className="annotation-record">
            <p className="annotation-empty">{t("annotation.empty")}</p>
            <div className="annotation-actions">
              {onSave && (
                <button type="button" disabled={busy} onClick={() => setEditing(newLevel)}>
                  {t("annotation.write")}
                </button>
              )}
              {onRegenerate && (
                <button type="button" disabled={busy} onClick={() => void regenerate(newLevel)}>
                  {busy ? t("annotation.generating") : t("annotation.generate")}
                </button>
              )}
            </div>
          </div>
        ))}
      {err && <p className="annotation-err">{err}</p>}
    </details>
  );
}

// AnnotationEditor is the inline brief + abstract form. It checks the length
// caps before sending; a refusal from the runtime is shown under the form.
function AnnotationEditor({
  level,
  brief: initialBrief,
  abstract: initialAbstract,
  onSave,
  onCancel,
}: {
  level: AnnotationLevel;
  brief: string;
  abstract: string;
  onSave: (brief: string, abstract: string) => Promise<void>;
  onCancel: () => void;
}) {
  const t = useExT();
  const [brief, setBrief] = useState(initialBrief);
  const [abstract, setAbstract] = useState(initialAbstract);
  const [saving, setSaving] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const problemMessage = annotationDraftMessage(brief, abstract);
  const problem = problemMessage && annotationText(problemMessage, t);

  const save = async () => {
    if (problem) {
      setErr(problem);
      return;
    }
    setSaving(true);
    setErr(null);
    try {
      await onSave(brief, abstract);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <form
      className="annotation-editor"
      onSubmit={(e) => {
        e.preventDefault();
        void save();
      }}
    >
      <label>
        <span>
          {t("annotation.briefLabel", {
            level: t(LEVEL_KEY[level] ?? "annotation.level.branch"),
            count: String(codePoints(brief)),
            max: String(BRIEF_MAX_CHARS),
          })}
        </span>
        <input
          value={brief}
          onChange={(e) => setBrief(e.target.value)}
          placeholder={t("annotation.briefPlaceholder")}
        />
      </label>
      <label>
        <span>
          {t("annotation.abstractLabel", { count: String(codePoints(abstract)), max: String(ABSTRACT_MAX_CHARS) })}
        </span>
        <textarea
          rows={6}
          value={abstract}
          onChange={(e) => setAbstract(e.target.value)}
          placeholder={t("annotation.abstractPlaceholder")}
        />
      </label>
      <p className="annotation-hint">{t("annotation.hint")}</p>
      {err && <p className="annotation-err">{err}</p>}
      <div className="annotation-actions">
        <button type="button" onClick={onCancel} disabled={saving}>
          {t("viewer.cancel")}
        </button>
        <button type="submit" className="primary" disabled={saving || !!problem}>
          {saving ? t("viewer.saving") : t("viewer.save")}
        </button>
      </div>
    </form>
  );
}
