import { useState } from "react";
import { type VolumeDefRow, type VolumeMode, createVolume } from "../api";
import { useKnowledgeT } from "../i18n/knowledge";

// VolumeEditModal — RFC AH Phase 4 create form for a dynamic VolumeDef.
//
// Create-only (a VolumeDef is FLAT — no edit/fork/promote/retire lifecycle).
// A volume is created by NAME + MODE only: the runtime DERIVES the on-disk
// path inside the operator-blessed dynamic_root (<root>/<tenant>/<name>), so
// there is no path field — the caller never supplies a host path. To repoint a
// name, delete/purge then create.
//
// Name charset mirrors the server's volumeNameRe (^[a-z0-9][a-z0-9_-]{0,63}$):
// the form validates it client-side for a friendly message, but the server is
// authoritative (a refusal surfaces in the error banner).

const NAME_RE = /^[a-z0-9][a-z0-9_-]{0,63}$/;
// An example name: an identifier, the same in every language.
const NAME_EXAMPLE = "repo-a";

export interface VolumeEditModalProps {
  /** Names already taken (static + dynamic) so create can warn before the
   *  server refuses a collision. */
  existingNames: string[];
  onClose: () => void;
  onSaved: (row: VolumeDefRow) => void;
}

export default function VolumeEditModal({
  existingNames,
  onClose,
  onSaved,
}: VolumeEditModalProps) {
  const t = useKnowledgeT();
  const [name, setName] = useState("");
  const [mode, setMode] = useState<VolumeMode>("rw");
  const [submitting, setSubmitting] = useState(false);
  const [err, setErr] = useState<string | null>(null);

  const trimmed = name.trim();
  const nameValid = NAME_RE.test(trimmed);
  const nameTaken = existingNames.includes(trimmed);
  const canSubmit = nameValid && !nameTaken && !submitting;

  const submit = async () => {
    setSubmitting(true);
    setErr(null);
    try {
      const row = await createVolume(trimmed, mode);
      onSaved(row);
    } catch (e) {
      setErr(explainRefusal(e instanceof Error ? e.message : String(e), t("knowledge.volumeEdit.noRoot")));
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <div className="modal-overlay" onClick={onClose}>
      <div className="modal library-modal" onClick={(e) => e.stopPropagation()}>
        <h3>{t("knowledge.volumeEdit.title")}</h3>

        <div className="library-modal-fields">
          <label className="library-modal-field">
            <span>{t("knowledge.volumeEdit.name")}</span>
            <input
              type="text"
              value={name}
              onChange={(e) => setName(e.target.value)}
              placeholder={NAME_EXAMPLE}
              autoFocus
            />
          </label>
          {trimmed !== "" && !nameValid && (
            <div className="library-modal-field-hint">
              {t.rich("knowledge.volumeEdit.nameHint", { underscore: <code>_</code>, dash: <code>-</code> })}
            </div>
          )}
          {nameTaken && (
            <div className="library-modal-field-hint">
              {t.rich("knowledge.volumeEdit.nameTaken", { name: <code>{trimmed}</code> })}
            </div>
          )}

          <label className="library-modal-field">
            <span>{t("knowledge.volumeEdit.mode")}</span>
            <select value={mode} onChange={(e) => setMode(e.target.value as VolumeMode)}>
              <option value="rw">{t("knowledge.volumeEdit.modeRw")}</option>
              <option value="ro">{t("knowledge.volumeEdit.modeRo")}</option>
            </select>
          </label>

          <div className="library-modal-field-hint">
            {t("knowledge.volumeEdit.pathHint")}
          </div>
        </div>

        {err && <div className="error-banner">{err}</div>}

        <div className="modal-buttons">
          <button type="button" onClick={onClose} disabled={submitting}>
            {t("knowledge.volumeEdit.cancel")}
          </button>
          <button type="button" className="primary" onClick={submit} disabled={!canSubmit}>
            {submitting ? t("knowledge.volumeEdit.creating") : t("knowledge.volumeEdit.create")}
          </button>
        </div>
      </div>
    </div>
  );
}

// explainRefusal lifts the human-readable text out of the substrate's
// {"code":"tool_refused","error":"…"} 422 envelope that jsonFetch surfaces in
// the thrown Error message; falls back to the raw message. noRoot is the
// page's own explanation of the one refusal it words itself.
function explainRefusal(msg: string, noRoot: string): string {
  if (msg.includes("no dynamic volume root configured")) return noRoot;
  const match = msg.match(/"error":"([^"]+)"/);
  if (match && match[1]) return match[1];
  return msg;
}
