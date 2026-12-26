import { useEffect, useId, useState } from "react";
import {
  createOutboundWebhookDef,
  forkOutboundWebhookDef,
  listCredentials,
  type OutboundLevel,
  type OutboundWebhookDefRow,
} from "../../api";
import { useIntegrationEditT } from "../../i18n/integrations";
import {
  OUTBOUND_AUTH_KINDS,
  OUTBOUND_METHODS,
  PARAM_TYPES,
  definitionFromForm,
  emptyParam,
  formFromDefinition,
  type KV,
  type OutboundForm,
  type ParamRow,
} from "./outbound";

// OutboundWebhookEditModal creates an outbound webhook (RFC HX) or writes a new
// version of one. It is the Integrations modal's sibling rather than a sixth
// kind of it: this definition is sent whole as `definition` (not an overlay),
// it is owned at a level, and its rules are the server's — the form checks only
// that a field is there and is a number or JSON, and shows a refusal as the
// server wrote it, which names the field.
//
// A credential is a "$cred:<name>" reference typed into a text field (the
// tenant's credential names are offered); the form never takes a secret value.

export interface OutboundWebhookEditModalProps {
  level: OutboundLevel;
  // create: a new name at `level`. fork: a new version of `source`'s name,
  // starting from `source` (whose definition must be loaded).
  mode: "create" | "fork";
  source?: OutboundWebhookDefRow;
  onClose: () => void;
  onSaved: (row: OutboundWebhookDefRow) => void;
}

export default function OutboundWebhookEditModal({ level, mode, source, onClose, onSaved }: OutboundWebhookEditModalProps) {
  const t = useIntegrationEditT();
  const ids = useId();
  const [name, setName] = useState(source?.name ?? "");
  const [note, setNote] = useState("");
  const [promote, setPromote] = useState(true);
  const [form, setForm] = useState<OutboundForm>(() => formFromDefinition(source?.definition));
  const [creds, setCreds] = useState<string[]>([]);
  const [submitting, setSubmitting] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const patch = (p: Partial<OutboundForm>) => setForm((f) => ({ ...f, ...p }));

  // The tenant's credential names, offered where a reference is typed. Best
  // effort: a caller who may not list them types the reference.
  useEffect(() => {
    let cancelled = false;
    listCredentials("tenant").then(
      (r) => {
        if (!cancelled) setCreds((r.credentials ?? []).filter((c) => !c.usage).map((c) => `$cred:${c.name}`));
      },
      () => {},
    );
    return () => {
      cancelled = true;
    };
  }, []);

  const submit = async () => {
    setErr(null);
    if (!name.trim()) {
      setErr(t("integrations.edit.ow.err.name"));
      return;
    }
    const out = definitionFromForm(form);
    if ("problem" in out) {
      const p = out.problem;
      setErr(
        p.kind === "required"
          ? t("integrations.edit.ow.err.required", { field: p.field })
          : p.kind === "number"
            ? t("integrations.edit.ow.err.number", { field: p.field })
            : t("integrations.edit.ow.err.json", { field: p.field, error: p.error }),
      );
      return;
    }
    setSubmitting(true);
    try {
      const w = {
        level,
        name: name.trim(),
        definition: out.definition,
        description: note.trim() || undefined,
        promote,
        parentDefID: source?.def_id,
      };
      onSaved(mode === "create" ? await createOutboundWebhookDef(w) : await forkOutboundWebhookDef(w));
    } catch (e) {
      // The server's own words: they name the field it refused.
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setSubmitting(false);
    }
  };

  const credList = `${ids}-creds`;
  const field = (suffix: string) => `${ids}-${suffix}`;
  const num = (key: keyof OutboundForm, label: string) => (
    <label className="library-modal-field">
      <span className="mono">{label}</span>
      <input
        type="text"
        inputMode="numeric"
        value={form[key] as string}
        onChange={(e) => patch({ [key]: e.target.value } as Partial<OutboundForm>)}
        disabled={submitting}
      />
    </label>
  );

  return (
    <div className="modal-overlay" onClick={submitting ? undefined : onClose}>
      <div
        className="modal library-modal"
        role="dialog"
        aria-modal="true"
        aria-labelledby={field("title")}
        onClick={(e) => e.stopPropagation()}
      >
        <h3 id={field("title")}>
          {t(mode === "create" ? "integrations.edit.title.create.outbound" : "integrations.edit.title.fork.outbound")}
        </h3>
        <p className="settings-help">
          {level.level === "user"
            ? t("integrations.edit.ow.level.user", { user: level.userId ?? "" })
            : t("integrations.edit.ow.level.tenant")}
          {mode === "fork" && source ? ` ${t("integrations.edit.ow.forkFrom", { version: String(source.version) })}` : ""}
        </p>

        <div className="library-form-row">
          <label htmlFor="ow-name">{t("integrations.edit.name")}</label>
          <input
            id="ow-name"
            type="text"
            value={name}
            onChange={(e) => setName(e.target.value)}
            disabled={mode === "fork" || submitting}
            /* i18n-allow: example name (identifier) */ placeholder="notify-crm"
            autoFocus={mode === "create"}
          />
        </div>
        <div className="library-form-row">
          <label htmlFor={field("purpose")}>
            {t("integrations.edit.ow.purpose")}
            <span className="library-modal-field-hint"> {t("integrations.edit.ow.purposeHint")}</span>
          </label>
          <input
            id={field("purpose")}
            type="text"
            value={form.description}
            onChange={(e) => patch({ description: e.target.value })}
            disabled={submitting}
          />
        </div>
        <div className="library-form-row">
          <label htmlFor="ow-url">
            {/* i18n-allow: config key */}url
            <span className="library-modal-field-hint"> {t("integrations.edit.ow.urlHint", { placeholder: "{name}" })}</span>
          </label>
          <input
            id="ow-url"
            type="text"
            value={form.url}
            onChange={(e) => patch({ url: e.target.value })}
            disabled={submitting}
            /* i18n-allow: example URL */ placeholder="https://crm.example.com/hooks/{topic}"
          />
        </div>
        <div className="library-form-row">
          <label htmlFor={field("urlcred")}>
            {/* i18n-allow: config key */}url_credential
            <span className="library-modal-field-hint"> {t("integrations.edit.ow.urlCredentialHint", { ref: "$cred:<name>" })}</span>
          </label>
          <input
            id={field("urlcred")}
            type="text"
            value={form.urlCredential}
            list={creds.length > 0 ? credList : undefined}
            onChange={(e) => patch({ urlCredential: e.target.value })}
            disabled={submitting}
            /* i18n-allow: example credential reference */ placeholder="$cred:teams-workflow"
          />
        </div>
        <div className="library-modal-field-row">
          <label className="library-modal-field">
            <span>{t("integrations.edit.ow.method")}</span>
            <select value={form.method} onChange={(e) => patch({ method: e.target.value as OutboundForm["method"] })} disabled={submitting}>
              {OUTBOUND_METHODS.map((m) => (
                <option key={m} value={m}>
                  {m}
                </option>
              ))}
            </select>
          </label>
          <label className="library-modal-field">
            <span>{t("integrations.edit.ow.auth")}</span>
            <select value={form.authKind} onChange={(e) => patch({ authKind: e.target.value as OutboundForm["authKind"] })} disabled={submitting}>
              <option value="">{t("integrations.edit.ow.authDefault")}</option>
              {OUTBOUND_AUTH_KINDS.map((k) => (
                <option key={k} value={k}>
                  {k}
                </option>
              ))}
            </select>
          </label>
        </div>
        {form.authKind !== "none" && (
          <div className="library-form-row">
            <label htmlFor={field("cred")}>
              {/* i18n-allow: config key */}auth.credential
              <span className="library-modal-field-hint"> {t("integrations.edit.ow.credentialHint", { ref: "$cred:<name>" })}</span>
            </label>
            <input
              id={field("cred")}
              type="text"
              value={form.credential}
              list={creds.length > 0 ? credList : undefined}
              onChange={(e) => patch({ credential: e.target.value })}
              disabled={submitting}
              /* i18n-allow: example credential reference */ placeholder="$cred:crm-token"
            />
          </div>
        )}
        {form.authKind === "header" && (
          <div className="library-form-row">
            <label htmlFor={field("header")}>
              {/* i18n-allow: config key */}auth.header
              <span className="library-modal-field-hint"> {t("integrations.edit.ow.headerHint")}</span>
            </label>
            <input
              id={field("header")}
              type="text"
              value={form.authHeader}
              onChange={(e) => patch({ authHeader: e.target.value })}
              disabled={submitting}
              /* i18n-allow: example header name */ placeholder="X-Api-Key"
            />
          </div>
        )}
        <KVRows
          label={t("integrations.edit.ow.headers")}
          hint={t("integrations.edit.ow.headersHint", { ref: "$cred:<name>" })}
          rows={form.headers}
          setRows={(headers) => patch({ headers })}
          keyLabel={t("integrations.edit.ow.headerName")}
          valueLabel={t("integrations.edit.ow.headerValue")}
          listId={creds.length > 0 ? credList : undefined}
          submitting={submitting}
        />
        <div className="library-form-row">
          <label htmlFor={field("signing")}>
            {/* i18n-allow: config key */}signing_secret
            <span className="library-modal-field-hint"> {t("integrations.edit.ow.signingHint")}</span>
          </label>
          <input
            id={field("signing")}
            type="text"
            value={form.signingSecret}
            list={creds.length > 0 ? credList : undefined}
            onChange={(e) => patch({ signingSecret: e.target.value })}
            disabled={submitting}
            /* i18n-allow: example credential reference */ placeholder="$cred:crm-signing"
          />
        </div>
        {creds.length > 0 && (
          <datalist id={credList}>
            {creds.map((c) => (
              <option key={c} value={c} />
            ))}
          </datalist>
        )}

        <ParamRows rows={form.params} setRows={(params) => patch({ params })} submitting={submitting} />

        <div className="library-form-row">
          <label htmlFor={field("schema")}>
            {/* i18n-allow: config key with its format */}body_schema (JSON)
            <span className="library-modal-field-hint"> {t("integrations.edit.ow.bodySchemaHint")}</span>
          </label>
          <textarea
            id={field("schema")}
            className="mono"
            rows={4}
            value={form.bodySchema}
            onChange={(e) => patch({ bodySchema: e.target.value })}
            disabled={submitting}
            /* i18n-allow: example JSON */ placeholder='{"type": "object", "required": ["title"]}'
          />
        </div>

        <fieldset className="library-form-row">
          <legend>{t("integrations.edit.ow.modes")}</legend>
          <label>
            <input type="checkbox" checked={form.call} onChange={(e) => patch({ call: e.target.checked })} disabled={submitting} />{" "}
            {t("integrations.edit.ow.mode.call", { value: "call" })}
          </label>
          <label>
            <input type="checkbox" checked={form.send} onChange={(e) => patch({ send: e.target.checked })} disabled={submitting} />{" "}
            {t("integrations.edit.ow.mode.send", { value: "send" })}
          </label>
        </fieldset>

        <fieldset className="library-form-row">
          <legend>{t("integrations.edit.ow.limits")}</legend>
          <div className="library-modal-field-row">
            {num("timeoutMs", "timeout_ms")}
            {num("retries", "retries")}
          </div>
          <div className="library-modal-field-row">
            {num("maxRequestBytes", "max_request_bytes")}
            {num("maxResponseBytes", "max_response_bytes")}
          </div>
          <div className="library-modal-field-row">
            {num("sendMaxAttempts", "send.max_attempts")}
            {num("sendMaxAgeSeconds", "send.max_age_seconds")}
          </div>
          <div className="library-modal-field-row">
            {num("rateRpm", "rate_limit.requests_per_minute")}
            {num("rateBurst", "rate_limit.burst")}
          </div>
        </fieldset>

        <div className="library-form-row library-form-row-checkbox">
          <label>
            <input type="checkbox" checked={form.enabled} onChange={(e) => patch({ enabled: e.target.checked })} disabled={submitting} />{" "}
            {t("integrations.edit.ow.enabled")}
            <span className="library-modal-field-hint"> {t("integrations.edit.ow.enabledHint")}</span>
          </label>
        </div>
        <div className="library-form-row">
          <label htmlFor={field("note")}>{t("integrations.edit.ow.note")}</label>
          <input
            id={field("note")}
            type="text"
            value={note}
            onChange={(e) => setNote(e.target.value)}
            disabled={submitting}
            placeholder={t("integrations.edit.ow.notePlaceholder")}
          />
        </div>
        <div className="library-form-row library-form-row-checkbox">
          <label>
            <input type="checkbox" checked={promote} onChange={(e) => setPromote(e.target.checked)} disabled={submitting} />{" "}
            {t("integrations.edit.promote")}
          </label>
        </div>

        {err && (
          <div className="modal-err" role="alert">
            {err}
          </div>
        )}
        <div className="modal-buttons">
          <button type="button" onClick={onClose} disabled={submitting}>
            {t("integrations.edit.cancel")}
          </button>
          <button type="button" className="primary" onClick={() => void submit()} disabled={submitting}>
            {t(submitting ? "integrations.edit.saving" : mode === "create" ? "integrations.edit.create" : "integrations.edit.saveFork")}
          </button>
        </div>
      </div>
    </div>
  );
}

function KVRows(props: {
  label: string;
  hint: string;
  rows: KV[];
  setRows: (v: KV[]) => void;
  keyLabel: string;
  valueLabel: string;
  listId?: string;
  submitting: boolean;
}) {
  const t = useIntegrationEditT();
  const update = (i: number, p: Partial<KV>) => props.setRows(props.rows.map((r, j) => (j === i ? { ...r, ...p } : r)));
  return (
    <div className="library-form-row">
      <label>
        {props.label}
        <span className="library-modal-field-hint"> — {props.hint}</span>
        <button
          type="button"
          className="library-schema-hint-toggle"
          onClick={() => props.setRows([...props.rows, { key: "", value: "" }])}
          disabled={props.submitting}
        >
          {t("integrations.edit.addRow")}
        </button>
      </label>
      <div className="library-headers-grid">
        {props.rows.map((r, i) => (
          <div key={i} className="library-header-row">
            <input
              type="text"
              aria-label={props.keyLabel}
              placeholder={props.keyLabel}
              value={r.key}
              onChange={(e) => update(i, { key: e.target.value })}
              disabled={props.submitting}
            />
            <input
              type="text"
              aria-label={props.valueLabel}
              placeholder={props.valueLabel}
              value={r.value}
              list={props.listId}
              onChange={(e) => update(i, { value: e.target.value })}
              disabled={props.submitting}
            />
            <button
              type="button"
              onClick={() => props.setRows(props.rows.filter((_, j) => j !== i))}
              disabled={props.submitting}
              title={t("integrations.edit.remove")}
              aria-label={t("integrations.edit.remove")}
            >
              ×
            </button>
          </div>
        ))}
      </div>
    </div>
  );
}

function ParamRows({ rows, setRows, submitting }: { rows: ParamRow[]; setRows: (v: ParamRow[]) => void; submitting: boolean }) {
  const t = useIntegrationEditT();
  const update = (i: number, p: Partial<ParamRow>) => setRows(rows.map((r, j) => (j === i ? { ...r, ...p } : r)));
  return (
    <div className="library-form-row">
      <label>
        {t("integrations.edit.ow.params")}
        <span className="library-modal-field-hint"> — {t("integrations.edit.ow.paramsHint")}</span>
        <button
          type="button"
          className="library-schema-hint-toggle"
          onClick={() => setRows([...rows, emptyParam()])}
          disabled={submitting}
        >
          {t("integrations.edit.addRow")}
        </button>
      </label>
      {rows.map((r, i) => (
        <fieldset key={i} className="library-form-row">
          <div className="library-modal-field-row">
            <label className="library-modal-field">
              <span>{t("integrations.edit.ow.param.name")}</span>
              <input type="text" value={r.name} onChange={(e) => update(i, { name: e.target.value })} disabled={submitting} />
            </label>
            <label className="library-modal-field">
              <span>{t("integrations.edit.ow.param.in")}</span>
              <select value={r.in} onChange={(e) => update(i, { in: e.target.value as ParamRow["in"] })} disabled={submitting}>
                <option value="path">{/* i18n-allow: wire value */}path</option>
                <option value="query">{/* i18n-allow: wire value */}query</option>
              </select>
            </label>
            <label className="library-modal-field">
              <span>{t("integrations.edit.ow.param.type")}</span>
              <select value={r.type} onChange={(e) => update(i, { type: e.target.value as ParamRow["type"] })} disabled={submitting}>
                <option value="">{/* i18n-allow: wire value, the default */}string</option>
                {PARAM_TYPES.filter((p) => p !== "string").map((p) => (
                  <option key={p} value={p}>
                    {p}
                  </option>
                ))}
              </select>
            </label>
          </div>
          <div className="library-modal-field-row">
            <label className="library-modal-field">
              <span>{t("integrations.edit.ow.param.enum")}</span>
              <input type="text" value={r.enumList} onChange={(e) => update(i, { enumList: e.target.value })} disabled={submitting} />
            </label>
            <label className="library-modal-field">
              <span>{t("integrations.edit.ow.param.pattern")}</span>
              <input type="text" className="mono" value={r.pattern} onChange={(e) => update(i, { pattern: e.target.value })} disabled={submitting} />
            </label>
            <label className="library-modal-field">
              <span>{t("integrations.edit.ow.param.maxLength")}</span>
              <input type="text" inputMode="numeric" value={r.maxLength} onChange={(e) => update(i, { maxLength: e.target.value })} disabled={submitting} />
            </label>
          </div>
          <div className="library-modal-field-row">
            <label className="library-modal-field">
              <span>{t("integrations.edit.ow.param.description")}</span>
              <input type="text" value={r.description} onChange={(e) => update(i, { description: e.target.value })} disabled={submitting} />
            </label>
            <label className="library-modal-field">
              <span>
                <input
                  type="checkbox"
                  checked={r.in === "path" || r.required}
                  disabled={submitting || r.in === "path"}
                  onChange={(e) => update(i, { required: e.target.checked })}
                />{" "}
                {t("integrations.edit.ow.param.required")}
              </span>
            </label>
            <button
              type="button"
              onClick={() => setRows(rows.filter((_, j) => j !== i))}
              disabled={submitting}
              aria-label={t("integrations.edit.ow.param.remove", { name: r.name || String(i + 1) })}
              title={t("integrations.edit.ow.param.remove", { name: r.name || String(i + 1) })}
            >
              ×
            </button>
          </div>
        </fieldset>
      ))}
    </div>
  );
}
