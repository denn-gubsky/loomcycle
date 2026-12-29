import { useState } from "react";
import {
  FoldedFieldList,
  headersProblem,
  hookDefRegistry,
  nameProblem,
  type DefValue,
} from "@loomcycle/def-fields";
import type { DefRow } from "../types";
import { useLibraryData } from "../lib/dataLayer";
import { useErrorText } from "../lib/errorText";
import { editText, type EditMessage } from "../lib/editText";
import { forkOverlay, sourceHookOverlay } from "../lib/hookDefOverlay";
import { explainServerErrorOf } from "./LibraryEditModal";
import { useLibT } from "../i18n/text";
import { codeLock } from "../lib/codeLock";

// HookDefEditModal creates or forks a HookDef: one hook, stored once and named
// wherever it is used (an agent's hooks, a tool's own hooks, a team). Every
// field comes from the def-fields registry, so the form is exactly the stored
// definition and nothing else.

export interface HookDefEditModalProps {
  mode: "create" | "fork";
  forkSource?: DefRow;
  /** The caller may not store new or changed code; the server refuses it. */
  codeReadOnly?: boolean;
  onClose: () => void;
  onSaved: (row: DefRow) => void;
}

// hookDefProblemOf reports what would stop the save, or null. The name and
// header checks are def-fields' own, and so is their wording (passed as text).
export function hookDefProblemOf(name: string, v: DefValue): EditMessage | null {
  const n = nameProblem(name.trim());
  if (n) return { text: n };
  if (typeof v.event !== "string" || v.event === "") return { key: "hookEdit.problem.event" };
  const body = (v.body ?? {}) as { kind?: string; code?: string; url?: string; headers?: Record<string, string> };
  if (body.kind !== "code-js" && body.kind !== "http") return { key: "hookEdit.problem.bodyKind" };
  if (body.kind === "code-js") {
    if (!body.code?.trim()) return { key: "hookEdit.problem.codeNeedsCode" };
    if (body.url || body.headers) return { key: "hookEdit.problem.codeTakesNoUrl" };
  } else {
    if (!body.url?.startsWith("http://") && !body.url?.startsWith("https://")) return { key: "hookEdit.problem.httpNeedsUrl" };
    if (body.code) return { key: "hookEdit.problem.httpTakesNoCode" };
    const h = headersProblem(body.headers);
    if (h) return { text: h };
  }
  return null;
}

export default function HookDefEditModal({ mode, forkSource, codeReadOnly, onClose, onSaved }: HookDefEditModalProps) {
  const data = useLibraryData();
  const errorText = useErrorText();
  const t = useLibT();
  const [name, setName] = useState(forkSource?.name ?? "");
  const source = sourceHookOverlay(forkSource?.definition);
  const [value, setValue] = useState<DefValue>(source);
  const [promote, setPromote] = useState(mode === "create");
  const [submitting, setSubmitting] = useState(false);
  const [err, setErr] = useState<string | null>(null);

  const submit = async () => {
    const problem = hookDefProblemOf(name, value);
    if (problem) {
      setErr(editText(problem, t));
      return;
    }
    setErr(null);
    setSubmitting(true);
    try {
      const row =
        mode === "create"
          ? await data.createDef("hookdef", name.trim(), { ...value }, promote)
          : await data.forkDef("hookdef", name.trim(), forkOverlay(source, value), promote, forkSource?.def_id);
      onSaved(row);
    } catch (e) {
      setErr(errorText(e, (x) => editText(explainServerErrorOf(x), t)));
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <div className="modal-overlay" onClick={submitting ? undefined : onClose}>
      <div className="modal library-modal" onClick={(e) => e.stopPropagation()}>
        <h3>
          {mode === "create"
            ? t("hookEdit.titleNew")
            : forkSource?.name != null
              ? t("hookEdit.titleFork", { name: forkSource.name })
              : t("hookEdit.titleForkUnnamed")}
        </h3>

        <div className="library-form-row">
          <label htmlFor="lib-hook-name">{t("edit.name")}</label>
          <input
            id="lib-hook-name" type="text" value={name} placeholder="deny-internal-http"
            disabled={mode === "fork" || submitting} autoFocus={mode === "create"}
            onChange={(e) => setName(e.target.value)}
          />
        </div>

        <div className="library-form-row">
          <FoldedFieldList
            registry={hookDefRegistry}
            value={value}
            onChange={setValue}
            disabled={submitting}
            {...codeLock(codeReadOnly)}
            defaultOpenGroups={["What it answers", "Body"]}
          />
        </div>

        <div className="library-form-row library-form-row-checkbox">
          <label>
            <input type="checkbox" checked={promote} disabled={submitting}
              onChange={(e) => setPromote(e.target.checked)} />{" "}
            {t("edit.promote")}
          </label>
        </div>

        {err && <div className="modal-err">{err}</div>}

        <div className="modal-buttons">
          <button type="button" onClick={onClose} disabled={submitting}>{t("edit.cancel")}</button>
          <button type="button" className="primary" onClick={submit} disabled={submitting}>
            {submitting ? t("edit.saving") : mode === "create" ? t("edit.submit.create") : t("edit.submit.fork")}
          </button>
        </div>
      </div>
    </div>
  );
}
