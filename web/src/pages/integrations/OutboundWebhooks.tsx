import { useEffect, useMemo, useState } from "react";
import {
  deleteOutboundWebhookDef,
  getOutboundWebhookDef,
  listOutboundWebhookDeliveries,
  listOutboundWebhookVersions,
  listUsers,
  promoteOutboundWebhookDef,
  retireOutboundWebhookDef,
  testOutboundWebhookDef,
  type OutboundDeliveryState,
  type OutboundLevel,
  type OutboundWebhookDefRow,
  type OutboundWebhookDelivery,
  type OutboundWebhookNameSummary,
  type OutboundWebhookTestResult,
} from "../../api";
import Combobox from "../../components/Combobox";
import { DetailHeader, MetaGrid } from "../../components/console/parts";
import { useIntegrationsT, type IntegrationsT } from "../../i18n/integrations";
import { paramNames, summarize } from "./outbound";
import { Field, KVField, MetaRow, Pills, numStr, obj, str, strMap } from "./renderers";

// The outbound webhooks section of the Integrations page (RFC HX): the
// overview (whose webhooks — the tenant's or one user's — and a table of them)
// and one webhook's pane (its versions, the definition, the lifecycle actions,
// a test request and its deliveries). Everything is read and written through
// POST /v1/_outboundwebhookdef; a refusal is shown as the server wrote it.

// OutboundEntry is one name at the level shown, with its active version's
// definition once read (for the table's host / method / modes / enabled).
export interface OutboundEntry extends OutboundWebhookNameSummary {
  active?: OutboundWebhookDefRow;
}

const STATES: OutboundDeliveryState[] = ["queued", "delivered", "failed", "dead"];

export function levelLabel(t: IntegrationsT, level: OutboundLevel): string {
  return level.level === "user"
    ? t("integrations.outbound.showing.user", { user: level.userId ?? "" })
    : t("integrations.outbound.showing.tenant");
}

// LevelPicker chooses whose webhooks are shown: the tenant's, or one user's
// (typed, with the users this tenant has seen offered, as the top bar's user
// field offers them).
export function LevelPicker({ level, onChange }: { level: OutboundLevel; onChange: (l: OutboundLevel) => void }) {
  const t = useIntegrationsT();
  const [mode, setMode] = useState(level.level);
  const [draft, setDraft] = useState(level.userId ?? "");
  const [known, setKnown] = useState<string[] | null>(null);
  useEffect(() => {
    let cancelled = false;
    listUsers().then(
      (r) => {
        if (!cancelled) setKnown((r.users ?? []).map((u) => u.user_id).filter(Boolean));
      },
      () => {
        if (!cancelled) setKnown(null);
      },
    );
    return () => {
      cancelled = true;
    };
  }, []);
  return (
    <form
      className="integ-outbound-level"
      onSubmit={(e) => {
        e.preventDefault();
        if (mode === "tenant") onChange({ level: "tenant" });
        else if (draft.trim()) onChange({ level: "user", userId: draft.trim() });
      }}
    >
      <fieldset>
        <legend>{t("integrations.outbound.level")}</legend>
        <label>
          <input
            type="radio"
            name="outbound-level"
            checked={mode === "tenant"}
            onChange={() => {
              setMode("tenant");
              onChange({ level: "tenant" });
            }}
          />{" "}
          {t("integrations.outbound.level.tenant")}
        </label>
        <label>
          <input type="radio" name="outbound-level" checked={mode === "user"} onChange={() => setMode("user")} />{" "}
          {t("integrations.outbound.level.user")}
        </label>
      </fieldset>
      {mode === "user" && (
        <div className="integ-outbound-user">
          <label htmlFor="outbound-user">{t("integrations.outbound.user")}</label>
          <Combobox
            id="outbound-user"
            value={draft}
            onChange={setDraft}
            onPick={(id) => {
              setDraft(id);
              if (id) onChange({ level: "user", userId: id });
            }}
            rows={known ? (q) => known.filter((u) => u.toLowerCase().includes(q.toLowerCase())).map((u) => ({ id: u, label: u })) : null}
            placeholder={t("integrations.outbound.userPlaceholder")}
            listLabel={t("integrations.outbound.userKnown")}
            toggleLabel={t("integrations.outbound.userShowKnown")}
          />
          <button type="submit" className="console-btn" disabled={!draft.trim()}>
            {t("integrations.outbound.show")}
          </button>
          {!draft.trim() && <span className="settings-help">{t("integrations.outbound.needUser")}</span>}
        </div>
      )}
    </form>
  );
}

// OutboundOverview is the right pane when the section is selected.
export function OutboundOverview({
  level,
  onLevel,
  entries,
  err,
  onCreate,
  onOpen,
}: {
  level: OutboundLevel;
  onLevel: (l: OutboundLevel) => void;
  entries: OutboundEntry[];
  err: string | null;
  onCreate: () => void;
  onOpen: (name: string) => void;
}) {
  const t = useIntegrationsT();
  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[{ label: t("integrations.title") }, { label: t("integrations.family.outbound") }]}
        actions={
          <button type="button" className="console-primary" onClick={onCreate} disabled={level.level === "user" && !level.userId}>
            {t("integrations.family.outbound.new")}
          </button>
        }
      />
      <div className="console-detail-body">
        <p className="settings-help">{t("integrations.family.outbound.about")}</p>
        <LevelPicker level={level} onChange={onLevel} />
        <p className="settings-help">{levelLabel(t, level)}</p>
        {err && <div className="settings-error">{t("integrations.outbound.loadFailed", { error: err })}</div>}
        {!err && entries.length === 0 && (
          <p className="settings-help">
            {t("integrations.outbound.none", { tool: "OutboundWebhookDef", route: "POST /v1/_outboundwebhookdef" })}
          </p>
        )}
        {entries.length > 0 && (
          <table className="settings-table">
            <thead>
              <tr>
                <th>{t("integrations.outbound.col.name")}</th>
                <th>{t("integrations.outbound.col.host")}</th>
                <th>{t("integrations.outbound.col.method")}</th>
                <th>{t("integrations.outbound.col.modes")}</th>
                <th>{t("integrations.outbound.col.enabled")}</th>
                <th>{t("integrations.outbound.col.versions")}</th>
                <th>{t("integrations.outbound.col.active")}</th>
              </tr>
            </thead>
            <tbody>
              {entries.map((e) => {
                const sum = e.active ? summarize(e.active.definition) : undefined;
                return (
                  <tr key={e.name}>
                    <td>
                      <button type="button" className="console-btn" onClick={() => onOpen(e.name)}>
                        {e.name}
                      </button>
                    </td>
                    <td className="mono">{sum?.host ?? ""}</td>
                    <td className="mono">{sum?.method ?? ""}</td>
                    <td className="mono">{sum ? sum.modes.join(", ") : ""}</td>
                    <td>{sum ? t(sum.enabled ? "integrations.outbound.yes" : "integrations.outbound.no") : ""}</td>
                    <td>{e.version_count}</td>
                    <td>{e.active ? `v${e.active.version}` : t("integrations.outbound.noneActive")}</td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        )}
      </div>
    </div>
  );
}

// OutboundDetail is one webhook's pane.
export function OutboundDetail({
  level,
  entry,
  onSelectSection,
  onNewVersion,
  onChanged,
}: {
  level: OutboundLevel;
  entry: OutboundEntry;
  onSelectSection: () => void;
  onNewVersion: (from: OutboundWebhookDefRow) => void;
  onChanged: () => void;
}) {
  const t = useIntegrationsT();
  const [versions, setVersions] = useState<OutboundWebhookDefRow[]>([]);
  const [shownID, setShownID] = useState("");
  const [shown, setShown] = useState<OutboundWebhookDefRow | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const [actionErr, setActionErr] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  // Bumped after an action: retiring or restoring a version that is not the
  // active one changes nothing the name's summary carries, so the versions
  // are read again on this rather than on the summary.
  const [reload, setReload] = useState(0);

  useEffect(() => {
    let cancelled = false;
    setErr(null);
    listOutboundWebhookVersions(level, entry.name).then(
      (rows) => {
        if (!cancelled) setVersions(rows);
      },
      (e: Error) => {
        if (!cancelled) setErr(e.message);
      },
    );
    return () => {
      cancelled = true;
    };
  }, [level, entry.name, entry.version_count, entry.active_def_id, reload]);

  const sorted = useMemo(() => [...versions].sort((a, b) => b.version - a.version), [versions]);
  const shownRow =
    sorted.find((v) => v.def_id === shownID) ??
    sorted.find((v) => v.def_id === entry.active_def_id) ??
    sorted.find((v) => !v.retired) ??
    sorted[0];

  // A listing leaves the definition out: read the version shown whole.
  useEffect(() => {
    if (!shownRow) return;
    let cancelled = false;
    getOutboundWebhookDef(shownRow.def_id).then(
      (row) => {
        if (!cancelled) setShown(row);
      },
      (e: Error) => {
        if (!cancelled) setErr(e.message);
      },
    );
    return () => {
      cancelled = true;
    };
  }, [shownRow?.def_id, shownRow?.retired]);

  const act = async (fn: () => Promise<unknown>) => {
    setBusy(true);
    setActionErr(null);
    try {
      await fn();
      setReload((r) => r + 1);
      onChanged();
    } catch (e) {
      setActionErr(t("integrations.outbound.detail.failed", { error: e instanceof Error ? e.message : String(e) }));
    } finally {
      setBusy(false);
    }
  };

  const row = shown && shownRow && shown.def_id === shownRow.def_id ? shown : null;
  const isActive = (r: OutboundWebhookDefRow) => r.def_id === entry.active_def_id;
  const v = (r: OutboundWebhookDefRow) => String(r.version);

  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[{ label: t("integrations.family.outbound"), onClick: onSelectSection }, { label: entry.name }]}
        actions={
          row && (
            <>
              <button type="button" disabled={busy} onClick={() => onNewVersion(row)} title={t("integrations.outbound.detail.newVersionTitle", { version: v(row) })}>
                {t("integrations.outbound.detail.newVersion")}
              </button>
              {!isActive(row) && !row.retired && (
                <button
                  type="button"
                  disabled={busy}
                  onClick={() => void act(() => promoteOutboundWebhookDef(row.def_id))}
                  title={t("integrations.outbound.detail.promoteTitle", { version: v(row) })}
                >
                  {t("integrations.outbound.detail.promote")}
                </button>
              )}
              {row.retired ? (
                <button
                  type="button"
                  disabled={busy}
                  onClick={() => void act(() => retireOutboundWebhookDef(row.def_id, false))}
                  title={t("integrations.outbound.detail.restoreTitle", { version: v(row) })}
                >
                  {t("integrations.outbound.detail.restore")}
                </button>
              ) : (
                <button
                  type="button"
                  className="danger"
                  disabled={busy}
                  onClick={() => {
                    if (window.confirm(t("integrations.confirmRetire", { name: row.name, version: v(row) }))) {
                      void act(() => retireOutboundWebhookDef(row.def_id, true));
                    }
                  }}
                  title={t("integrations.detail.retireTitle", { version: v(row) })}
                >
                  {t("integrations.detail.retire")}
                </button>
              )}
              <button
                type="button"
                className="danger"
                disabled={busy}
                onClick={() => {
                  if (window.confirm(t("integrations.outbound.detail.confirmDelete", { name: row.name, version: v(row) }))) {
                    void act(() => deleteOutboundWebhookDef(row.def_id));
                  }
                }}
                title={t("integrations.outbound.detail.deleteTitle", { version: v(row) })}
              >
                {t("integrations.outbound.detail.delete")}
              </button>
            </>
          )
        }
      />
      <div className="console-detail-body">
        {err && <div className="settings-error">{t("integrations.detail.loadFailed", { error: err })}</div>}
        {actionErr && (
          <div className="settings-error" role="alert">
            {actionErr}
          </div>
        )}
        {!row && !err && <p className="settings-help">{t("integrations.detail.loading")}</p>}
        {row && (
          <>
            <div className="integ-summary">
              <span className="console-mark">{`v${row.version}`}</span>
              {isActive(row) ? (
                <span className="integ-active">{t("integrations.detail.active")}</span>
              ) : (
                <span className="console-mark console-mark-warn">
                  {t(row.retired ? "integrations.detail.retired" : entry.active_def_id ? "integrations.detail.notActive" : "integrations.detail.noneActive")}
                </span>
              )}
              {summarize(row.definition).enabled ? null : (
                <span className="console-mark console-mark-warn">{t("integrations.outbound.detail.disabled")}</span>
              )}
              {row.level === "user" && <span className="console-mark">{t("integrations.outbound.detail.level.user", { user: row.user_id })}</span>}
            </div>
            <MetaGrid
              rows={[
                ["def_id", <code key="id">{row.def_id}</code>],
                [t("integrations.detail.created"), row.created_at ? <time dateTime={row.created_at}>{row.created_at}</time> : null],
                [t("integrations.detail.createdBy"), row.created_by || null],
                [t("integrations.detail.forkedFrom"), parentLabel(row, versions)],
                [t("integrations.outbound.detail.note"), row.description || null],
              ]}
            />
            <div className="console-section-label">{t("integrations.detail.definition")}</div>
            <OutboundDefinition def={row.definition} />
          </>
        )}
        {sorted.length > 1 && (
          <>
            <div className="console-section-label">{t("integrations.detail.versions", { count: sorted.length })}</div>
            <ul className="integ-versions" role="listbox" aria-label={t("integrations.detail.versionsLabel")}>
              {sorted.map((r) => (
                <li key={r.def_id} role="option" aria-selected={r.def_id === shownRow?.def_id}>
                  <button
                    type="button"
                    className={`integ-version${r.def_id === shownRow?.def_id ? " selected" : ""}`}
                    onClick={() => setShownID(r.def_id)}
                  >
                    <span className="integ-version-n">{`v${r.version}`}</span>
                    <code>{r.def_id}</code>
                    {isActive(r) && <span className="integ-active">{t("integrations.detail.active")}</span>}
                    {r.retired && <span className="console-mark console-mark-warn">{t("integrations.detail.retired")}</span>}
                    <span className="integ-version-when">{r.created_at ? r.created_at.slice(0, 10) : ""}</span>
                  </button>
                </li>
              ))}
            </ul>
          </>
        )}
        {row && <TestPanel key={row.def_id} row={row} />}
        <DeliveriesPanel level={level} name={entry.name} />
      </div>
    </div>
  );
}

function parentLabel(row: OutboundWebhookDefRow, all: OutboundWebhookDefRow[]): string | null {
  if (!row.parent_def_id) return null;
  const p = all.find((v) => v.def_id === row.parent_def_id);
  return p ? `v${p.version}` : row.parent_def_id;
}

// OutboundDefinition draws a definition. Field keys stay as written.
export function OutboundDefinition({ def }: { def: Record<string, unknown> | undefined }) {
  const t = useIntegrationsT();
  const d = obj(def);
  const auth = obj(d.auth);
  const send = obj(d.send);
  const rl = obj(d.rate_limit);
  const sum = summarize(d);
  const params = Object.entries(obj(d.params)).map(([name, raw]) => {
    const p = obj(raw);
    const where = [str(p.in), str(p.type)].filter(Boolean).join(" ");
    const line = t("integrations.outbound.def.param", { name, where });
    return p.required === false ? t("integrations.outbound.def.optional", { param: line }) : line;
  });
  return (
    <div className="def-body">
      {str(d.description) && <Field label={t("integrations.def.description")} value={str(d.description)} />}
      <MetaRow
        items={[
          ["url", str(d.url)],
          ["url_credential", str(d.url_credential)],
          ["method", sum.method],
          ["modes", sum.modes.join(", ")],
          ["enabled", String(sum.enabled)],
          ["auth.kind", str(auth.kind)],
          ["auth.credential", str(auth.credential)],
          ["auth.header", str(auth.header)],
          ["signing_secret", str(d.signing_secret)],
          ["timeout_ms", numStr(d.timeout_ms)],
          ["retries", numStr(d.retries)],
          ["max_request_bytes", numStr(d.max_request_bytes)],
          ["max_response_bytes", numStr(d.max_response_bytes)],
          ["send.max_attempts", numStr(send.max_attempts)],
          ["send.max_age_seconds", numStr(send.max_age_seconds)],
          ["rate_limit.rpm", numStr(rl.requests_per_minute)],
          ["rate_limit.burst", numStr(rl.burst)],
        ]}
      />
      {params.length > 0 && <Pills label={t("integrations.outbound.def.params")} items={params} />}
      <KVField label="headers" map={strMap(d.headers)} />
      {d.body_schema !== undefined && (
        <div className="def-field">
          <span className="def-field-label" data-i18n-ignore>
            {/* i18n-allow: config key */}body_schema
          </span>
          <pre className="def-prompt mono">{JSON.stringify(d.body_schema, null, 2)}</pre>
        </div>
      )}
      {(str(d.url_credential) || str(auth.credential) || str(d.signing_secret)) && <p className="settings-help">{t("integrations.outbound.def.credentials")}</p>}
    </div>
  );
}

// TestPanel sends one real request through the version shown.
function TestPanel({ row }: { row: OutboundWebhookDefRow }) {
  const t = useIntegrationsT();
  const names = paramNames(row.definition);
  const [params, setParams] = useState<Record<string, string>>({});
  const [body, setBody] = useState("");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const [res, setRes] = useState<OutboundWebhookTestResult | null>(null);
  const send = async () => {
    setErr(null);
    setRes(null);
    let parsed: unknown = undefined;
    if (body.trim()) {
      try {
        parsed = JSON.parse(body);
      } catch (e) {
        setErr(t("integrations.outbound.test.bodyInvalid", { error: e instanceof Error ? e.message : String(e) }));
        return;
      }
    }
    const given = Object.fromEntries(Object.entries(params).filter(([, v]) => v !== ""));
    setBusy(true);
    try {
      setRes(await testOutboundWebhookDef(row.def_id, given, parsed));
    } catch (e) {
      setErr(t("integrations.outbound.test.failed", { error: e instanceof Error ? e.message : String(e) }));
    } finally {
      setBusy(false);
    }
  };
  return (
    <details className="integ-outbound-test">
      <summary className="console-section-label">{t("integrations.outbound.test.title")}</summary>
      <p className="settings-warning" role="note">
        {t("integrations.outbound.test.warning", { version: String(row.version) })}
      </p>
      {names.length > 0 && (
        <fieldset>
          <legend>{t("integrations.outbound.test.params")}</legend>
          {names.map((n) => (
            <label key={n} className="library-modal-field">
              <span className="mono">{n}</span>
              <input type="text" value={params[n] ?? ""} onChange={(e) => setParams({ ...params, [n]: e.target.value })} disabled={busy} />
            </label>
          ))}
        </fieldset>
      )}
      <label className="library-modal-field">
        <span>{t("integrations.outbound.test.body")}</span>
        <textarea className="mono" rows={4} value={body} onChange={(e) => setBody(e.target.value)} disabled={busy} />
      </label>
      <button type="button" className="danger" onClick={() => void send()} disabled={busy}>
        {t(busy ? "integrations.outbound.test.sending" : "integrations.outbound.test.send")}
      </button>
      {err && (
        <div className="settings-error" role="alert">
          {err}
        </div>
      )}
      {res && (
        <div className="def-body" role="status">
          <MetaGrid
            rows={[
              [t("integrations.outbound.test.status"), `${res.status} · ${t(res.ok ? "integrations.outbound.test.ok" : "integrations.outbound.test.notOk")}`],
              [t("integrations.outbound.test.time"), t("integrations.outbound.test.duration", { ms: String(res.duration_ms) })],
              ["delivery_id", <code key="d">{res.delivery_id}</code>],
            ]}
          />
          {res.headers && Object.keys(res.headers).length > 0 && (
            <div className="def-field">
              <span className="def-field-label">{t("integrations.outbound.test.headers")}</span>
              <pre className="def-prompt mono">{Object.entries(res.headers).map(([k, v]) => `${k}: ${v}`).join("\n")}</pre>
            </div>
          )}
          <div className="def-field">
            <span className="def-field-label">{t("integrations.outbound.test.answer")}</span>
            <pre className="def-prompt mono">{res.body}</pre>
          </div>
          {res.truncated && <p className="settings-help">{t("integrations.outbound.test.truncated")}</p>}
          <p className="settings-help">{t("integrations.outbound.test.masked")}</p>
        </div>
      )}
    </details>
  );
}

// DeliveriesPanel lists the webhook's queued sends, a page at a time.
function DeliveriesPanel({ level, name }: { level: OutboundLevel; name: string }) {
  const t = useIntegrationsT();
  const [state, setState] = useState<OutboundDeliveryState | "">("");
  const [rows, setRows] = useState<OutboundWebhookDelivery[]>([]);
  const [next, setNext] = useState<string | undefined>(undefined);
  const [loading, setLoading] = useState(false);
  const [err, setErr] = useState<string | null>(null);

  const load = async (before?: string) => {
    setLoading(true);
    setErr(null);
    try {
      const page = await listOutboundWebhookDeliveries(level, name, { state, before });
      setRows((cur) => (before ? [...cur, ...(page.deliveries ?? [])] : page.deliveries ?? []));
      setNext(page.next_before);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setLoading(false);
    }
  };
  useEffect(() => {
    void load();
    // A new filter or webhook starts from the newest again.
  }, [level, name, state]);

  return (
    <section className="integ-outbound-deliveries" aria-label={t("integrations.outbound.deliveries.title")}>
      <div className="console-section-label">{t("integrations.outbound.deliveries.title")}</div>
      <p className="settings-help">{t("integrations.outbound.deliveries.about")}</p>
      <label className="library-modal-field">
        <span>{t("integrations.outbound.deliveries.state")}</span>
        <select value={state} onChange={(e) => setState(e.target.value as OutboundDeliveryState | "")}>
          <option value="">{t("integrations.outbound.deliveries.all")}</option>
          {STATES.map((s) => (
            <option key={s} value={s}>
              {t(`integrations.outbound.state.${s}`)}
            </option>
          ))}
        </select>
      </label>
      {err && <div className="settings-error">{t("integrations.outbound.deliveries.failed", { error: err })}</div>}
      {!err && !loading && rows.length === 0 && <p className="settings-help">{t("integrations.outbound.deliveries.none")}</p>}
      {rows.length > 0 && (
        <table className="settings-table">
          <thead>
            <tr>
              <th>{t("integrations.outbound.deliveries.col.id")}</th>
              <th>{t("integrations.outbound.deliveries.col.state")}</th>
              <th>{t("integrations.outbound.deliveries.col.attempts")}</th>
              <th>{t("integrations.outbound.deliveries.col.lastStatus")}</th>
              <th>{t("integrations.outbound.deliveries.col.lastError")}</th>
              <th>{t("integrations.outbound.deliveries.col.queued")}</th>
              <th>{t("integrations.outbound.deliveries.col.when")}</th>
              <th>{t("integrations.outbound.deliveries.col.run")}</th>
            </tr>
          </thead>
          <tbody>
            {rows.map((d) => (
              <tr key={d.delivery_id}>
                <td>
                  <code>{d.delivery_id}</code>
                </td>
                <td>{STATES.includes(d.state) ? t(`integrations.outbound.state.${d.state}`) : d.state}</td>
                <td>{d.attempts}</td>
                <td>{d.last_status ?? ""}</td>
                <td className="mono">{d.last_error ?? ""}</td>
                <td>
                  <time dateTime={d.queued_at}>{d.queued_at}</time>
                </td>
                <td>
                  {d.finished_at ? (
                    <time dateTime={d.finished_at}>{d.finished_at}</time>
                  ) : d.next_attempt_at ? (
                    <>
                      <time dateTime={d.next_attempt_at}>{d.next_attempt_at}</time>
                      {d.gives_up_at && <> · {t("integrations.outbound.deliveries.givesUp", { when: d.gives_up_at })}</>}
                    </>
                  ) : null}
                </td>
                <td>{d.run_id ? <code>{d.run_id}</code> : null}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {loading && <p className="settings-help">{t("integrations.outbound.deliveries.loading")}</p>}
      {next && !loading && (
        <button type="button" className="console-btn" onClick={() => void load(next)}>
          {t("integrations.outbound.deliveries.more")}
        </button>
      )}
    </section>
  );
}
