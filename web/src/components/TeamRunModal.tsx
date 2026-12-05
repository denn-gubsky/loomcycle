import { useEffect, useState } from "react";
import { useNavigate } from "react-router-dom";
import {
  type DocumentRow,
  type TeamNameSummary,
  documentQueryChunks,
  documentQueryDocuments,
  getTeamDef,
  runTeam,
} from "../api";
import { runRowHref } from "../lib/runLineage";
import {
  type ChunkOption,
  type EntryForm,
  type FieldValue,
  type FormField,
  type FormValues,
  type VarField,
  type VarValues,
  buildInput,
  buildVars,
  chunkOptions,
  chunkPickerEnabled,
  declaredVars,
  entryForm,
  initialValues,
  initialVarValues,
  setFieldValue,
  varValueProblem,
} from "../lib/teamStart";
import { startMessages, useAgentsT } from "../i18n/agents";

// TeamRunModal starts a walk of a team from its input form. It reads the team's
// ACTIVE version (what op=run starts — not the editor's unsaved text), renders
// the entry state's form, and starts the walk detached so the page never waits
// on it; the walk view then opens on the returned run id. The server checks
// the input and names a bad field in its refusal, shown next to the form. A
// team that declares variables also gets one box per variable, starting at its
// default; only the ones changed are sent (see buildVars).

const msg = (e: unknown) => (e instanceof Error ? e.message : String(e));

export default function TeamRunModal({ team, onClose }: { team: TeamNameSummary; onClose: () => void }) {
  const t = useAgentsT();
  const navigate = useNavigate();
  const [form, setForm] = useState<EntryForm | null>(null);
  const [loadErr, setLoadErr] = useState("");
  const [values, setValues] = useState<FormValues>({});
  const [text, setText] = useState("");
  const [varFields, setVarFields] = useState<VarField[]>([]);
  const [varValues, setVarValues] = useState<VarValues>({});
  const [err, setErr] = useState("");
  const [submitting, setSubmitting] = useState(false);

  useEffect(() => {
    const defId = team.active_def_id;
    if (!defId) return;
    let cancelled = false;
    void (async () => {
      try {
        const d = await getTeamDef(defId);
        // Like the editor: `definition` normally arrives inlined as an object.
        const def = typeof d.definition === "string" ? JSON.parse(d.definition) : d.definition;
        if (cancelled) return;
        const f = entryForm(def);
        setForm(f);
        if (f.kind === "schema") setValues(initialValues(f.fields));
        const vf = declaredVars(def);
        setVarFields(vf);
        setVarValues(initialVarValues(vf));
      } catch (e) {
        if (!cancelled) setLoadErr(msg(e));
      }
    })();
    return () => {
      cancelled = true;
    };
  }, [team.active_def_id]);

  const submit = async () => {
    if (!form) return;
    setErr("");
    let input = text;
    if (form.kind === "schema") {
      const built = buildInput(form.fields, values, startMessages(t));
      if (!built.ok) {
        setErr(built.error);
        return;
      }
      input = built.input;
    }
    const vars = buildVars(varFields, varValues, startMessages(t));
    if (!vars.ok) {
      setErr(vars.error);
      return;
    }
    setSubmitting(true);
    try {
      const res = await runTeam(team.name, input, vars.vars);
      navigate(runRowHref({ runId: res.run_id, agentId: `team:${team.name}` }));
    } catch (e) {
      setErr(msg(e));
      setSubmitting(false);
    }
  };

  return (
    <div className="modal-overlay" onClick={onClose}>
      <div className="modal library-modal" onClick={(e) => e.stopPropagation()}>
        <h3>{t("agents.teamRun.title", { team: team.name })}</h3>
        {!team.active_def_id && <div className="error-banner">{t("agents.teamRun.noActive")}</div>}
        {loadErr && <div className="error-banner">{t("agents.teamRun.loadFailed", { error: loadErr })}</div>}
        {team.active_def_id && !form && !loadErr && <p style={{ opacity: 0.7 }}>{t("agents.teamRun.loading")}</p>}

        {form?.kind === "schema" && (
          <TeamRunFields
            fields={form.fields}
            values={values}
            disabled={submitting}
            onChange={(name, v) => setValues((cur) => setFieldValue(form.fields, cur, name, v))}
          />
        )}
        {form?.kind === "text" && (
          <div className="library-modal-fields">
            <label className="library-modal-field">
              <span>{t("agents.teamRun.input")}</span>
              <textarea
                rows={8}
                value={text}
                onChange={(e) => setText(e.target.value)}
                disabled={submitting}
                placeholder={t("agents.teamRun.inputPlaceholder")}
              />
            </label>
          </div>
        )}
        {form && varFields.length > 0 && (
          <TeamRunVars
            fields={varFields}
            values={varValues}
            disabled={submitting}
            onChange={(name, v) => setVarValues((cur) => ({ ...cur, [name]: v }))}
          />
        )}

        {err && <div className="error-banner">{err}</div>}

        <div className="modal-buttons">
          <button type="button" onClick={onClose} disabled={submitting}>
            {t("agents.teamRun.cancel")}
          </button>
          <button type="button" className="primary" onClick={() => void submit()} disabled={submitting || !form}>
            {submitting ? t("agents.teamRun.starting") : t("agents.teamRun.run")}
          </button>
        </div>
      </div>
    </div>
  );
}

export interface TeamRunFieldsProps {
  fields: FormField[];
  values: FormValues;
  disabled: boolean;
  onChange: (name: string, v: FieldValue) => void;
}

// TeamRunFields renders the schema form's controls; data for the pickers is
// loaded by the picker controls themselves.
export function TeamRunFields({ fields, values, disabled, onChange }: TeamRunFieldsProps) {
  return (
    <div className="library-modal-fields">
      {fields.map((f) => (
        <FieldControl key={f.name} field={f} fields={fields} values={values} disabled={disabled} onChange={onChange} />
      ))}
    </div>
  );
}

export interface TeamRunVarsProps {
  fields: VarField[];
  values: VarValues;
  disabled: boolean;
  onChange: (name: string, v: string) => void;
}

// TeamRunVars renders one box per declared variable. The name is fixed (the
// server takes only declared ones); the box starts at the default, which the
// hint repeats so a person who edits it can see — and restore — what it was.
export function TeamRunVars({ fields, values, disabled, onChange }: TeamRunVarsProps) {
  const t = useAgentsT();
  const m = startMessages(t);
  return (
    <fieldset className="library-modal-fields team-run-vars">
      <legend>{t("agents.teamRun.variables")}</legend>
      {fields.map((f) => {
        const v = values[f.name] ?? f.defaultValue;
        const changed = v !== f.defaultValue;
        const problem = varValueProblem(v, m);
        return (
          <label key={f.name} className="library-modal-field">
            <span>
              <code>{f.name}</code>
              <span className="library-modal-field-hint">
                {" "}
                {t("agents.teamRun.default", { value: f.defaultValue === "" ? t("agents.teamRun.empty") : f.defaultValue })}
                {changed && (v === "" ? t("agents.teamRun.blanked") : t("agents.teamRun.changed"))}
              </span>
            </span>
            <textarea
              rows={2}
              value={v}
              onChange={(e) => onChange(f.name, e.target.value)}
              disabled={disabled}
              placeholder={f.defaultValue === "" ? t("agents.teamRun.empty") : f.defaultValue}
              spellCheck={false}
            />
            {changed && (
              <button type="button" className="team-run-var-reset" onClick={() => onChange(f.name, f.defaultValue)} disabled={disabled}>
                {t("agents.teamRun.useDefault")}
              </button>
            )}
            {problem && <span className="team-run-var-problem">{problem}</span>}
          </label>
        );
      })}
    </fieldset>
  );
}

function FieldLabel({ field }: { field: FormField }) {
  const t = useAgentsT();
  return (
    <span>
      {field.label}
      {field.required && (
        <span className="team-run-required" title={t("agents.teamRun.required")} aria-label={t("agents.teamRun.required")}>
          {" "}*
        </span>
      )}
      {field.description && <span className="library-modal-field-hint"> — {field.description}</span>}
    </span>
  );
}

function FieldControl({
  field, fields, values, disabled, onChange,
}: {
  field: FormField;
  fields: FormField[];
  values: FormValues;
  disabled: boolean;
  onChange: (name: string, v: FieldValue) => void;
}) {
  const t = useAgentsT();
  const v = values[field.name];
  const s = typeof v === "string" ? v : "";
  const set = (x: FieldValue) => onChange(field.name, x);

  if (field.kind === "boolean") {
    return (
      <label className="library-modal-field memory-modal-checkbox-field">
        <FieldLabel field={field} />
        <input type="checkbox" checked={v === true} onChange={(e) => set(e.target.checked)} disabled={disabled} />
      </label>
    );
  }

  let control;
  switch (field.kind) {
    case "number":
    case "integer":
      control = (
        <input type="number" step={field.kind === "integer" ? 1 : "any"} value={s} onChange={(e) => set(e.target.value)} disabled={disabled} />
      );
      break;
    case "enum":
      control = (
        <select value={s} onChange={(e) => set(e.target.value)} disabled={disabled}>
          <option value="">—</option>
          {(field.enumValues ?? []).map((ev, i) => (
            <option key={i} value={String(i)}>
              {typeof ev === "string" ? ev : JSON.stringify(ev)}
            </option>
          ))}
        </select>
      );
      break;
    case "json":
      control = (
        <textarea rows={4} value={s} onChange={(e) => set(e.target.value)} disabled={disabled} spellCheck={false} placeholder={t("agents.teamRun.jsonPlaceholder")} />
      );
      break;
    case "document":
      control = <DocumentPicker field={field} value={s} disabled={disabled} onChange={set} />;
      break;
    case "chunk": {
      const docName = field.picker?.kind === "chunk" ? field.picker.document : "";
      const docField = fields.find((x) => x.name === docName);
      control = (
        <ChunkPicker
          field={field}
          value={s}
          documentId={String(values[docName] ?? "")}
          documentLabel={docField?.label ?? docName}
          disabled={disabled || !chunkPickerEnabled(field, values)}
          onChange={set}
        />
      );
      break;
    }
    default:
      control = <input type="text" value={s} onChange={(e) => set(e.target.value)} disabled={disabled} />;
  }
  return (
    <label className="library-modal-field">
      <FieldLabel field={field} />
      {control}
    </label>
  );
}

// DocumentPicker lists the documents in the picker's scope (optionally under a
// Path prefix). If the list cannot be read it degrades to a text box, so an id
// can still be typed in.
function DocumentPicker({
  field, value, disabled, onChange,
}: {
  field: FormField;
  value: string;
  disabled: boolean;
  onChange: (v: string) => void;
}) {
  const t = useAgentsT();
  const picker = field.picker?.kind === "document" ? field.picker : undefined;
  const scope = picker?.scope ?? "user";
  const underPath = picker?.underPath;
  const [docs, setDocs] = useState<DocumentRow[] | null>(null);
  const [loadErr, setLoadErr] = useState("");

  useEffect(() => {
    let cancelled = false;
    setDocs(null);
    setLoadErr("");
    documentQueryDocuments(scope, underPath).then(
      (r) => {
        if (!cancelled) setDocs(r.documents ?? []);
      },
      (e) => {
        if (!cancelled) setLoadErr(msg(e));
      },
    );
    return () => {
      cancelled = true;
    };
  }, [scope, underPath]);

  if (loadErr) {
    return (
      <>
        <input type="text" value={value} onChange={(e) => onChange(e.target.value)} disabled={disabled} placeholder={t("agents.teamRun.documentId")} />
        <span className="library-modal-field-hint">{t("agents.teamRun.noDocuments", { error: loadErr })}</span>
      </>
    );
  }
  const where = underPath
    ? t("agents.teamRun.whereUnder", { scope, path: underPath })
    : t("agents.teamRun.where", { scope });
  return (
    <>
      <select value={value} onChange={(e) => onChange(e.target.value)} disabled={disabled || docs === null}>
        <option value="">
          {docs === null
            ? t("agents.teamRun.loading")
            : docs.length === 0
              ? t("agents.teamRun.noneWhere", { where })
              : t("agents.teamRun.chooseDocument")}
        </option>
        {(docs ?? []).map((d) => (
          <option key={d.document_id} value={d.document_id}>
            {d.title || d.document_id}
          </option>
        ))}
      </select>
      <span className="library-modal-field-hint">{t("agents.teamRun.from", { where })}</span>
    </>
  );
}

// ChunkPicker lists the chosen document's chunks, indented by depth; it waits
// (disabled) until that document is chosen.
function ChunkPicker({
  field, value, documentId, documentLabel, disabled, onChange,
}: {
  field: FormField;
  value: string;
  documentId: string;
  documentLabel: string;
  disabled: boolean;
  onChange: (v: string) => void;
}) {
  const t = useAgentsT();
  const picker = field.picker?.kind === "chunk" ? field.picker : undefined;
  const scope = picker?.scope ?? "user";
  const depth = picker?.depth;
  const [opts, setOpts] = useState<ChunkOption[] | null>(null);
  const [loadErr, setLoadErr] = useState("");

  useEffect(() => {
    setOpts(null);
    setLoadErr("");
    if (!documentId) return;
    let cancelled = false;
    documentQueryChunks(documentId, scope).then(
      (r) => {
        if (!cancelled) setOpts(chunkOptions(r.chunks ?? [], depth));
      },
      (e) => {
        if (!cancelled) setLoadErr(msg(e));
      },
    );
    return () => {
      cancelled = true;
    };
  }, [documentId, scope, depth]);

  if (loadErr) {
    return (
      <>
        <input type="text" value={value} onChange={(e) => onChange(e.target.value)} disabled={disabled} placeholder={t("agents.teamRun.chunkId")} />
        <span className="library-modal-field-hint">{t("agents.teamRun.noChunks", { error: loadErr })}</span>
      </>
    );
  }
  const placeholder = !documentId
    ? t("agents.teamRun.chooseFirst", { document: documentLabel })
    : opts === null
      ? t("agents.teamRun.loading")
      : opts.length === 0
        ? t("agents.teamRun.noChunkOptions")
        : t("agents.teamRun.chooseChunk");
  return (
    <select value={value} onChange={(e) => onChange(e.target.value)} disabled={disabled || opts === null}>
      <option value="">{placeholder}</option>
      {(opts ?? []).map((o) => (
        <option key={o.id} value={o.id}>
          {"  ".repeat(o.depth - 1)}
          {o.title}
        </option>
      ))}
    </select>
  );
}
