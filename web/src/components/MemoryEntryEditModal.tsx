import { useState } from "react";
import {
  type MemoryEntry,
  type MemoryEntrySetRequest,
  setMemoryEntry,
} from "../api";
import { useKnowledgeT } from "../i18n/knowledge";

// MemoryEntryEditModal — v0.11.5 simple set/edit form for one
// (scope, scope_id, key) memory row. Idempotent PUT: existing rows
// are overwritten in place; new ones are created.
//
// Value is edited as JSON text so structured values + plain strings
// are both expressible. The validation pass parses + re-stringifies
// before submit so malformed JSON surfaces locally.
//
// embed (boolean) is exposed when the operator wired memory.embedder
// yaml; otherwise the server-side path returns embedded:false with a
// warning that the modal surfaces in the response banner.
//
// scope + scope_id default from the current selection in MemoryView
// — they're locked in edit mode (the URL is the row identity) but
// editable in create mode so operators can choose where to write.

export type MemoryEntryEditMode = "create" | "edit";

// The scope values and the example ids and key are identifiers (wire values),
// the same in every language.
const SCOPES = ["agent", "user"] as const;
const EXAMPLE_KEY = "company-policy";
const EXAMPLE_JSON = '{"format": "json"}';

export interface MemoryEntryEditModalProps {
  mode: MemoryEntryEditMode;
  scope: string;
  scopeID: string;
  existing?: MemoryEntry;
  onClose: () => void;
  onSaved: () => void;
}

export default function MemoryEntryEditModal({
  mode,
  scope: initialScope,
  scopeID: initialScopeID,
  existing,
  onClose,
  onSaved,
}: MemoryEntryEditModalProps) {
  const t = useKnowledgeT();
  const [scope, setScope] = useState(initialScope || "user");
  const [scopeID, setScopeID] = useState(initialScopeID);
  const [key, setKey] = useState(existing?.key ?? "");
  const [valueText, setValueText] = useState(() => {
    if (existing) return safePretty(existing.value);
    return "";
  });
  const [embed, setEmbed] = useState(false);
  const [ttlSeconds, setTtlSeconds] = useState("");
  const [submitting, setSubmitting] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const [warning, setWarning] = useState<string | null>(null);

  const submit = async () => {
    setSubmitting(true);
    setErr(null);
    setWarning(null);
    let parsed: unknown;
    try {
      parsed = JSON.parse(valueText);
    } catch (e) {
      setErr(t("knowledge.memoryEdit.badJson", { error: e instanceof Error ? e.message : "" }));
      setSubmitting(false);
      return;
    }
    const body: MemoryEntrySetRequest = { value: parsed, embed };
    const ttl = parseInt(ttlSeconds, 10);
    if (Number.isFinite(ttl) && ttl > 0) body.ttl_seconds = ttl;
    try {
      const resp = await setMemoryEntry(scope, scopeID, key, body);
      if (embed && resp.embed_warning) {
        setWarning(t("knowledge.memoryEdit.embedFailed", { warning: resp.embed_warning }));
        // Don't auto-close on a warning — operator should see it.
        setSubmitting(false);
        return;
      }
      onSaved();
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <div className="modal-overlay" onClick={onClose}>
      <div className="modal library-modal" onClick={(e) => e.stopPropagation()}>
        <h3>
          {mode === "create"
            ? t("knowledge.memoryEdit.titleCreate")
            : t("knowledge.memoryEdit.titleEdit", { entry: `${scope}/${scopeID}/${existing?.key}` })}
        </h3>

        <div className="library-modal-fields">
          <div className="library-modal-field-row">
            <label className="library-modal-field">
              <span>{t("knowledge.memoryEdit.scope")}</span>
              <select
                value={scope}
                onChange={(e) => setScope(e.target.value)}
                disabled={mode === "edit"}
              >
                {SCOPES.map((s) => (
                  <option key={s} value={s}>
                    {s}
                  </option>
                ))}
              </select>
            </label>

            <label className="library-modal-field">
              <span>{t("knowledge.memoryEdit.scopeId")}</span>
              <input
                type="text"
                value={scopeID}
                onChange={(e) => setScopeID(e.target.value)}
                disabled={mode === "edit"}
                placeholder={scope === "user" ? "alice" : "researcher-agent"}
              />
            </label>
          </div>

          <label className="library-modal-field">
            <span>{t("knowledge.memoryEdit.key")}</span>
            <input
              type="text"
              value={key}
              onChange={(e) => setKey(e.target.value)}
              disabled={mode === "edit"}
              placeholder={EXAMPLE_KEY}
            />
          </label>

          <label className="library-modal-field">
            <span>{t("knowledge.memoryEdit.value")}</span>
            <textarea
              rows={8}
              value={valueText}
              onChange={(e) => setValueText(e.target.value)}
              placeholder={t("knowledge.memoryEdit.valuePlaceholder", { json: EXAMPLE_JSON })}
              spellCheck={false}
            />
          </label>

          <div className="library-modal-field-row">
            <label className="library-modal-field memory-modal-checkbox-field">
              <span>{t("knowledge.memoryEdit.embed")}</span>
              <input
                type="checkbox"
                checked={embed}
                onChange={(e) => setEmbed(e.target.checked)}
              />
            </label>

            <label className="library-modal-field">
              <span>{t("knowledge.memoryEdit.ttl")}</span>
              <input
                type="number"
                min="0"
                value={ttlSeconds}
                onChange={(e) => setTtlSeconds(e.target.value)}
                placeholder="3600"
              />
            </label>
          </div>
        </div>

        {err && <div className="error-banner">{err}</div>}
        {warning && <div className="warning-banner">{warning}</div>}

        <div className="modal-buttons">
          <button type="button" onClick={onClose} disabled={submitting}>
            {t("knowledge.memoryEdit.cancel")}
          </button>
          <button
            type="button"
            className="primary"
            onClick={submit}
            disabled={
              submitting ||
              !scope ||
              !scopeID.trim() ||
              !key.trim() ||
              !valueText.trim()
            }
          >
            {submitting ? t("knowledge.memoryEdit.saving") : t("knowledge.memoryEdit.save")}
          </button>
        </div>
      </div>
    </div>
  );
}

function safePretty(v: unknown): string {
  try {
    return JSON.stringify(v, null, 2);
  } catch {
    return String(v);
  }
}
