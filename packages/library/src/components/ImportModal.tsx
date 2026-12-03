import { useMemo, useState } from "react";

import type { LibraryEntry, ServerCapabilities } from "../types";
import { useLibraryData } from "../lib/dataLayer";
import { useErrorText } from "../lib/errorText";
import {
  detectKind,
  importText,
  parseSource,
  resolvePreview,
  type ImportCandidate,
  type ImportMessage,
  type PreviewRow,
} from "../lib/claudeImport";
import { useLibT } from "../i18n/text";
import { explainServerErrorOf } from "./LibraryEditModal";
import { editText } from "../lib/editText";

// LocalAgentSeed is what "Use with a local LLM" hands back to LibraryView to
// prefill an agent-create modal (RFC AU §"Use with a local LLM").
export interface LocalAgentSeed {
  skills: string[];
  mcpServers: string[];
}

export interface ImportModalProps {
  // The tenant's current Library entries — used for dry-run collision
  // resolution (create vs fork vs reclaim). Both kinds, since an mcp.json can
  // define servers regardless of which tab launched the import.
  skills: LibraryEntry[];
  mcp: LibraryEntry[];
  capabilities?: ServerCapabilities;
  isTenant: boolean;
  onClose: () => void;
  onImported: () => void; // refresh the Library
  onWireLocalAgent?: (seed: LocalAgentSeed) => void;
}

type Step = "source" | "preview" | "results";
type SourceKind = "auto" | "skill" | "mcp";

interface RowResult {
  status: "pending" | "ok" | "error" | "skipped";
  message?: string;
}

// ImportModal — RFC AU. A three-step flow (source → dry-run preview → commit)
// that ingests a Claude Code SKILL.md or mcp.json into the tenant's substrate
// via the existing create/fork endpoints. All parsing is client-side
// (claudeImport.ts); the server 422s remain authoritative.
export default function ImportModal(props: ImportModalProps) {
  const data = useLibraryData();
  const errorText = useErrorText();
  const t = useLibT();
  const msgText = (m: ImportMessage) => importText(m, t);
  const [step, setStep] = useState<Step>("source");
  const [text, setText] = useState("");
  const [filename, setFilename] = useState<string | undefined>(undefined);
  const [sourceKind, setSourceKind] = useState<SourceKind>("auto");
  const [parseErrors, setParseErrors] = useState<ImportMessage[]>([]);
  const [parseWarnings, setParseWarnings] = useState<ImportMessage[]>([]);
  const [candidates, setCandidates] = useState<ImportCandidate[]>([]);
  const [results, setResults] = useState<Record<number, RowResult>>({});
  const [committing, setCommitting] = useState(false);

  const stdioAllowed = props.capabilities?.mcp_allow_dynamic_stdio === true;
  const httpAllowlistConfigured =
    props.capabilities?.http_host_allowlist_configured === true;

  const rows: PreviewRow[] = useMemo(
    () =>
      resolvePreview(
        candidates,
        { skills: props.skills, mcp: props.mcp },
        { stdioAllowed, httpAllowlistConfigured, isTenant: props.isTenant },
      ),
    [candidates, props.skills, props.mcp, stdioAllowed, httpAllowlistConfigured, props.isTenant],
  );

  const importable = rows.filter((r) => r.action !== "blocked").length;

  const doParse = () => {
    const kind = sourceKind === "auto" ? detectKind(text, filename) : sourceKind;
    if (kind === "unknown") {
      setParseErrors([{ key: "import.source.unknownKind" }]);
      setParseWarnings([]);
      return;
    }
    const res = parseSource(text, kind, filename);
    setParseErrors(res.errors);
    setParseWarnings(res.warnings);
    if (res.candidates.length === 0) return;
    setCandidates(res.candidates);
    setResults({});
    setStep("preview");
  };

  const onFile = async (f: File | null) => {
    if (!f) return;
    setFilename(f.name);
    setText(await f.text());
    setParseErrors([]);
  };

  const renameCandidate = (i: number, name: string) =>
    setCandidates((cs) => cs.map((c, idx) => (idx === i ? { ...c, name } : c)));

  const commit = async () => {
    setCommitting(true);
    setStep("results");
    const next: Record<number, RowResult> = {};
    for (let i = 0; i < rows.length; i++) {
      const row = rows[i]!;
      if (row.action === "blocked") {
        next[i] = { status: "skipped", message: row.note && msgText(row.note) };
        setResults({ ...next });
        continue;
      }
      next[i] = { status: "pending" };
      setResults({ ...next });
      const kind = row.candidate.kind === "skill" ? "skilldef" : "mcpserverdef";
      try {
        // Imported defs are promoted (active) immediately — the operator
        // imported them to use them.
        if (row.action === "fork") {
          await data.forkDef(kind, row.candidate.name, row.candidate.overlay, true, row.parentDefId);
        } else {
          await data.createDef(kind, row.candidate.name, row.candidate.overlay, true);
        }
        next[i] = { status: "ok" };
      } catch (e) {
        next[i] = { status: "error", message: errorText(e, (err) => editText(explainServerErrorOf(err), t)) };
      }
      setResults({ ...next });
    }
    setCommitting(false);
    props.onImported();
  };

  const importedSkills = rows
    .filter((r, i) => results[i]?.status === "ok" && r.candidate.kind === "skill")
    .map((r) => r.candidate.name);
  const importedMcp = rows
    .filter((r, i) => results[i]?.status === "ok" && r.candidate.kind === "mcp-server")
    .map((r) => r.candidate.name);

  return (
    <div className="modal-overlay" onClick={committing ? undefined : props.onClose}>
      <div className="modal library-modal" onClick={(e) => e.stopPropagation()}>
        <h3>{t("import.title")}</h3>

        {step === "source" && (
          <>
            <p className="library-modal-field-hint">
              {t.rich("import.source.hint", {
                skill: <code>SKILL.md</code>,
                mcp: <code>mcp.json</code>,
                dotMcp: <code>.mcp.json</code>,
                tenant: <strong>{t("import.source.tenant")}</strong>,
              })}
            </p>
            <div className="library-form-row">
              <label htmlFor="import-file">{t("import.source.upload")}</label>
              <input
                id="import-file"
                type="file"
                accept=".md,.json,text/markdown,application/json"
                onChange={(e) => onFile(e.target.files?.[0] ?? null)}
                disabled={committing}
              />
            </div>
            <div className="library-form-row">
              <label htmlFor="import-text">{t("import.source.paste")}</label>
              <textarea
                id="import-text"
                className="library-prompt-textarea mono"
                value={text}
                onChange={(e) => {
                  setText(e.target.value);
                  setFilename(undefined);
                }}
                rows={12}
                spellCheck={false}
                placeholder={t("import.source.placeholder")}
                disabled={committing}
              />
            </div>
            <div className="library-form-row">
              <label>{t("import.source.type")}</label>
              <div className="library-radio-group">
                {(["auto", "skill", "mcp"] as SourceKind[]).map((k) => (
                  <label key={k}>
                    <input
                      type="radio"
                      name="import-kind"
                      checked={sourceKind === k}
                      onChange={() => setSourceKind(k)}
                      disabled={committing}
                    />{" "}
                    {t(k === "auto" ? "import.source.auto" : k === "skill" ? "import.source.skill" : "import.source.mcp")}
                  </label>
                ))}
              </div>
            </div>
            {parseErrors.map((e, i) => (
              <div key={i} className="modal-err">
                {msgText(e)}
              </div>
            ))}
            {parseWarnings.map((w, i) => (
              <div key={i} className="library-models-warning">
                {msgText(w)}
              </div>
            ))}
            <div className="modal-buttons">
              <button type="button" onClick={props.onClose}>
                {t("import.cancel")}
              </button>
              <button
                type="button"
                className="primary"
                onClick={doParse}
                disabled={!text.trim()}
              >
                {t("import.previewButton")}
              </button>
            </div>
          </>
        )}

        {step === "preview" && (
          <>
            <p className="library-modal-field-hint">
              {t("import.preview.hint", { importable, total: rows.length })}
            </p>
            {parseWarnings.map((w, i) => (
              <div key={i} className="library-models-warning">
                {msgText(w)}
              </div>
            ))}
            <div className="import-preview-list">
              {rows.map((row, i) => (
                <div
                  key={i}
                  className={
                    row.action === "blocked"
                      ? "import-row import-row-blocked"
                      : "import-row"
                  }
                >
                  <div className="import-row-head">
                    <span className={`import-action-badge import-action-${row.action}`}>
                      {t(`import.action.${row.action}` as const)}
                    </span>
                    <span className="def-pill mono">{row.candidate.kind}</span>
                    {row.candidate.transport && (
                      <span className="def-pill mono">{row.candidate.transport}</span>
                    )}
                    <input
                      type="text"
                      className="mono import-name-input"
                      value={row.candidate.name}
                      onChange={(e) => renameCandidate(i, e.target.value)}
                      disabled={committing}
                    />
                  </div>
                  {row.note && <div className="import-row-note">{msgText(row.note)}</div>}
                  {row.warnings.map((w, j) => (
                    <div key={j} className="import-row-warning">
                      {msgText(w)}
                    </div>
                  ))}
                </div>
              ))}
            </div>
            <div className="modal-buttons">
              <button type="button" onClick={() => setStep("source")} disabled={committing}>
                {t("import.back")}
              </button>
              <button
                type="button"
                className="primary"
                onClick={commit}
                disabled={committing || importable === 0}
              >
                {t("import.commit", { count: importable })}
              </button>
            </div>
          </>
        )}

        {step === "results" && (
          <>
            <div className="import-preview-list">
              {rows.map((row, i) => {
                const r = results[i];
                return (
                  <div key={i} className="import-row">
                    <div className="import-row-head">
                      <span className={`import-result-${r?.status ?? "pending"}`}>
                        {r?.status === "ok"
                          ? "✓"
                          : r?.status === "error"
                            ? "✗"
                            : r?.status === "skipped"
                              ? "—"
                              : "…"}
                      </span>
                      <span className="def-pill mono">{row.candidate.name}</span>
                    </div>
                    {r?.message && <div className="import-row-warning">{r.message}</div>}
                  </div>
                );
              })}
            </div>

            {!committing && (importedSkills.length > 0 || importedMcp.length > 0) && (
              <div className="library-models-warning">
                {importedMcp.length > 0
                  ? t.rich("import.local.mcpWarning", {
                      ignore: <strong>{t("import.local.ignore")}</strong>,
                      medium: <code>local-medium</code>,
                      coder: <code>local-coder</code>,
                    })
                  : t("import.local.skillsOnly")}
              </div>
            )}

            <div className="modal-buttons">
              {!committing &&
                props.onWireLocalAgent &&
                (importedSkills.length > 0 || importedMcp.length > 0) && (
                  <button
                    type="button"
                    onClick={() =>
                      props.onWireLocalAgent!({
                        skills: importedSkills,
                        mcpServers: importedMcp,
                      })
                    }
                  >
                    {t("import.useLocal")}
                  </button>
                )}
              <button
                type="button"
                className="primary"
                onClick={props.onClose}
                disabled={committing}
              >
                {t("import.done")}
              </button>
            </div>
          </>
        )}
      </div>
    </div>
  );
}
