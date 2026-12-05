import { useEffect, useMemo, useState } from "react";
import {
  OperatorTokenCreateResult,
  OperatorTokenNameSummary,
  TOKEN_SCOPES,
  WORKER_SHARED_SCOPE,
  listOperatorTokens,
  mintOperatorToken,
  retireOperatorToken,
  rotateOperatorToken,
} from "../api";
import { useFormat } from "@loomcycle/i18n";
import { useAccessT } from "../i18n/access";
import Splitter from "./Splitter";
import { CollapseButton, DetailHeader, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "./console/parts";

// TokenManager is the Access → Tokens page (RFC L token minting, web-reachable
// for no-shell deployments — RFC AR/TrueNAS). It mirrors the `loomcycle
// operator-token` CLI: generate a tenant/operator token (shown ONCE), list the
// existing tokens (one row per tenant and name), rotate, and retire. Rotate and
// retire act on the row's current def_id, never on the name. Admin-only — the page
// lists every token through GET /v1/_operatortokendef/names, which only an admin
// reaches, and the nav anchors /access/tokens on that route. (A tenant operator
// may mint its own tenant's scrape tokens through POST /v1/_operatortokendef, but
// not here.)
//
// Laid out as the two-pane console of the other Access pages: the tokens on the
// left, a section per tenant; the selected token on the right with Rotate and
// Retire in its header; + New opens the mint form there, and a minted or rotated
// secret is shown once at the top of the pane.
const DEFAULT_SCOPES = ["substrate:tenant"];
// Example values in the mint form's fields: identifiers, not prose.
const NAME_EXAMPLE = "jobember-prod";
const TENANT_EXAMPLE = "jobember";

// tokenKey identifies a token row: a name is unique only within its tenant.
export function tokenKey(t: Pick<OperatorTokenNameSummary, "tenant_id" | "name">): string {
  return `${t.tenant_id}/${t.name}`;
}

// groupTokens sorts the tokens the filter keeps under their tenant, the tenants by
// id, each tenant's tokens by name.
export function groupTokens(names: OperatorTokenNameSummary[], q: string): { tenant: string; rows: OperatorTokenNameSummary[] }[] {
  const t = q.trim().toLowerCase();
  const by = new Map<string, OperatorTokenNameSummary[]>();
  for (const n of names) {
    if (t && ![n.name, n.tenant_id, n.subject].some((x) => (x ?? "").toLowerCase().includes(t))) continue;
    const rows = by.get(n.tenant_id) ?? [];
    rows.push(n);
    by.set(n.tenant_id, rows);
  }
  return [...by.entries()]
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([tenant, rows]) => ({ tenant, rows: rows.sort((a, b) => a.name.localeCompare(b.name)) }));
}

type Selection = { kind: "token"; key: string } | { kind: "tenant"; tenant: string } | { kind: "new"; tenant?: string } | null;

export default function TokenManager() {
  const t = useAccessT();
  const fmt = useFormat();
  const [names, setNames] = useState<OperatorTokenNameSummary[]>([]);
  const [listErr, setListErr] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState(false);
  const [actionErr, setActionErr] = useState<string | null>(null);
  const [filter, setFilter] = useState("");
  const [closed, setClosed] = useState<ReadonlySet<string>>(new Set());
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.tokens.collapsed.tree");
  const [selection, setSelection] = useState<Selection>(null);

  // The show-once secret (from create OR rotate). Cleared by the operator.
  const [minted, setMinted] = useState<OperatorTokenCreateResult | null>(null);

  const refresh = async () => {
    setLoading(true);
    try {
      const resp = await listOperatorTokens();
      setNames(resp.names ?? []);
      setListErr(null);
    } catch (e) {
      setListErr(e instanceof Error ? e.message : String(e));
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => {
    void refresh();
  }, []);

  const grouped = useMemo(() => groupTokens(names, filter), [names, filter]);
  const filtering = filter.trim() !== "";
  const selected = selection?.kind === "token" ? names.find((n) => tokenKey(n) === selection.key) : undefined;

  // Open on the first token.
  useEffect(() => {
    if (selection || grouped.length === 0) return;
    setSelection({ kind: "token", key: tokenKey(grouped[0]!.rows[0]!) });
  }, [grouped, selection]);

  const toggle = (tenant: string) =>
    setClosed((cur) => {
      const n = new Set(cur);
      if (n.has(tenant)) n.delete(tenant);
      else n.add(tenant);
      return n;
    });

  const doRotate = async (tok: OperatorTokenNameSummary) => {
    if (busy || !tok.current_def_id) return;
    if (!confirm(t("access.tokens.confirmRotate", { name: tok.name, tenant: tok.tenant_id }))) {
      return;
    }
    setBusy(true);
    setActionErr(null);
    try {
      const res = await rotateOperatorToken(tok.current_def_id);
      setMinted(res);
      await refresh();
    } catch (e) {
      setActionErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  const doRetire = async (tok: OperatorTokenNameSummary) => {
    if (busy || !tok.current_def_id) return;
    if (!confirm(t("access.tokens.confirmRetire", { name: tok.name, tenant: tok.tenant_id }))) {
      return;
    }
    setBusy(true);
    setActionErr(null);
    try {
      await retireOperatorToken(tok.current_def_id);
      await refresh();
    } catch (e) {
      setActionErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  const tree = (
    <div className="console-pane">
      <div className="console-toolbar">
        <span className="console-tree-count">
          {t("access.tokens.count", { count: names.length })}
        </span>
        <div className="console-toolbar-actions">
          <button type="button" className="console-btn console-icon-btn" onClick={() => void refresh()} title={t("access.tokens.reload")} aria-label={t("access.tokens.reload")}>
            ↻
          </button>
          <button
            type="button"
            className="console-btn console-primary"
            onClick={() => setSelection({ kind: "new", tenant: selection?.kind === "tenant" ? selection.tenant : selected?.tenant_id })}
            title={t("access.tokens.newTitle")}
          >
            {t("access.tokens.new")}
          </button>
          <CollapseButton label={t("access.tokens.listLabel")} onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-find" role="search">
        <input
          type="search"
          placeholder={t("access.tokens.filterPlaceholder")}
          aria-label={t("access.tokens.filterLabel")}
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
        />
      </div>
      <div className="console-tree-box">
        {loading && names.length === 0 ? (
          <p className="console-tree-note">{t("access.tokens.loading")}</p>
        ) : (
          <ul className="etree" role="tree" aria-label={t("access.tokens.treeLabel")} onKeyDown={treeKeyDown}>
            {grouped.map(({ tenant, rows }) => {
              const tenantSelected = selection?.kind === "tenant" && selection.tenant === tenant;
              return (
                <TreeItem
                  key={tenant}
                  depth={0}
                  className="onto-section"
                  expandable
                  expanded={filtering || !closed.has(tenant)}
                  onToggle={() => toggle(tenant)}
                  selected={tenantSelected}
                  onSelect={() => setSelection({ kind: "tenant", tenant })}
                  tabbable={tenantSelected}
                  name={tenant || t("access.tokens.shared")}
                  title={t("access.tokens.tenantTitle", { tenant: tenant || t("access.tokens.shared") })}
                  count={
                    <span className="etree-count" aria-label={t("access.tokens.count", { count: rows.length })}>
                      {rows.length}
                    </span>
                  }
                >
                  {rows.map((tok) => {
                    const key = tokenKey(tok);
                    const isSel = selection?.kind === "token" && selection.key === key;
                    return (
                      <TreeItem
                        key={key}
                        depth={1}
                        expandable={false}
                        expanded={false}
                        onToggle={() => {}}
                        selected={isSel}
                        onSelect={() => setSelection({ kind: "token", key })}
                        tabbable={isSel}
                        name={tok.name}
                        title={t(tok.has_current ? "access.tokens.rowTitle" : "access.tokens.rowTitleRetired", {
                          name: tok.name,
                          subject: tok.subject,
                        })}
                        marks={
                          <span className="etree-marks">
                            {!tok.has_current && (
                              <span className="console-mark console-mark-warn">{t("access.tokens.retired")}</span>
                            )}
                            {tok.token_count > 1 && (
                              <span className="console-mark">{t("access.tokens.versions", { count: tok.token_count })}</span>
                            )}
                          </span>
                        }
                      />
                    );
                  })}
                </TreeItem>
              );
            })}
          </ul>
        )}
        {!loading && names.length === 0 && <p className="console-tree-note">{t("access.tokens.empty")}</p>}
        {filtering && names.length > 0 && grouped.length === 0 && (
          <p className="console-tree-note" role="status">
            {t("access.tokens.noMatch")}
          </p>
        )}
      </div>
    </div>
  );

  let detail;
  if (selection?.kind === "new") {
    detail = (
      <MintForm
        key={selection.tenant ?? ""}
        initialTenant={selection.tenant}
        onCancel={() => setSelection(null)}
        onMinted={async (res) => {
          setMinted(res);
          await refresh();
          setSelection({ kind: "token", key: tokenKey(res) });
        }}
      />
    );
  } else if (selected) {
    detail = (
      <div className="console-detail">
        <DetailHeader
          crumbs={[
            { label: selected.tenant_id || t("access.tokens.shared"), onClick: () => setSelection({ kind: "tenant", tenant: selected.tenant_id }) },
            { label: selected.name },
          ]}
          actions={
            <>
              <button
                type="button"
                onClick={() => void doRotate(selected)}
                disabled={busy || !selected.current_def_id}
                title={t("access.tokens.rotateTitle")}
              >
                {t("access.tokens.rotate")}
              </button>
              <button
                type="button"
                className="danger"
                onClick={() => void doRetire(selected)}
                disabled={busy || !selected.current_def_id}
                title={t("access.tokens.retireTitle")}
              >
                {t("access.tokens.retire")}
              </button>
            </>
          }
        />
        <div className="console-detail-body">
          {actionErr && <div className="settings-error">{actionErr}</div>}
          <MetaGrid
            rows={[
              [t("access.tokens.meta.name"), <code key="n">{selected.name}</code>],
              [t("access.tokens.meta.tenant"), <code key="t">{selected.tenant_id || t("access.tokens.shared")}</code>],
              [t("access.tokens.meta.subject"), <code key="s">{selected.subject}</code>],
              [
                t("access.tokens.meta.status"),
                selected.has_current ? (
                  <span key="st" className="status-pill status-ok">{t("access.tokens.active")}</span>
                ) : (
                  <span key="st" className="status-pill status-retired">{t("access.tokens.retired")}</span>
                ),
              ],
              [t("access.tokens.meta.versions"), fmt.number(selected.token_count)],
              [t("access.tokens.meta.currentDefId"), selected.current_def_id ? <code key="d">{selected.current_def_id}</code> : null],
              [
                t("access.tokens.meta.updated"),
                <time key="u" dateTime={selected.last_updated}>{fmt.dateTime(selected.last_updated)}</time>,
              ],
            ]}
          />
          {!selected.has_current && (
            <p className="settings-help">{t("access.tokens.retiredHelp")}</p>
          )}
        </div>
      </div>
    );
  } else {
    const tenant = selection?.kind === "tenant" ? selection.tenant : undefined;
    const rows = tenant !== undefined ? names.filter((n) => n.tenant_id === tenant) : [];
    detail = (
      <div className="console-detail">
        <DetailHeader
          crumbs={
            tenant !== undefined
              ? [{ label: t("access.tokens.title"), onClick: () => setSelection(null) }, { label: tenant || t("access.tokens.shared") }]
              : [{ label: t("access.tokens.title") }]
          }
          actions={
            <button type="button" className="console-primary" onClick={() => setSelection({ kind: "new", tenant })}>
              {t("access.tokens.newToken")}
            </button>
          }
        />
        <div className="console-detail-body">
          {tenant !== undefined && (
            <p className="settings-help">
              {t("access.tokens.tenantSummary", { count: rows.length, active: rows.filter((r) => r.has_current).length })}
            </p>
          )}
          <TokensAbout />
        </div>
      </div>
    );
  }

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>{t("access.tokens.title")}</h2>
        <span className="settings-muted">{t("access.tokens.adminOnly")}</span>
      </div>
      {listErr && <div className="settings-error">{listErr}</div>}
      <Splitter
        className="console-split"
        defaultLeftWidth={300}
        minLeftWidth={220}
        minRightWidth={460}
        storageKey="loomcycle.split.tokens"
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={<PaneRail label={t("access.tokens.listLabel")} onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">
          {minted && <TokenReveal minted={minted} onDismiss={() => setMinted(null)} />}
          {detail}
        </div>
      </Splitter>
    </div>
  );
}

function TokensAbout() {
  const t = useAccessT();
  return (
    <>
      <p className="settings-help">
        {t.rich("access.tokens.about.mint", {
          tenant: <code>{"tenant"}</code>,
          subject: <code>{"subject"}</code>,
          substrateTenant: <code>{"substrate:tenant"}</code>,
          once: <strong>{t("access.tokens.about.once")}</strong>,
        })}
      </p>
      <p className="settings-help">
        {t.rich("access.tokens.about.admin", {
          adminCliOnly: <strong>{t("access.tokens.about.adminCliOnly")}</strong>,
          substrateAdmin: <code>{"substrate:admin"}</code>,
          authToken: <code>{"LOOMCYCLE_AUTH_TOKEN"}</code>,
          command: <code>{"loomcycle operator-token create --tenant default --scopes substrate:admin --name <name>"}</code>,
        })}
      </p>
    </>
  );
}

// TokenReveal shows a just-minted or just-rotated secret once, at the top of the
// detail pane, until the operator dismisses it.
function TokenReveal({ minted, onDismiss }: { minted: OperatorTokenCreateResult; onDismiss: () => void }) {
  const t = useAccessT();
  const [copied, setCopied] = useState(false);
  const copyToken = async () => {
    try {
      await navigator.clipboard.writeText(minted.token);
      setCopied(true);
    } catch {
      // Clipboard may be unavailable (insecure context); the token is visible
      // for manual copy regardless.
    }
  };
  return (
    <div className="token-reveal tokens-reveal">
      <div className="token-reveal-head">
        <strong>{t("access.tokens.reveal.newFor", { name: minted.name })}</strong>
        <span className="token-reveal-warn">{minted.warning}</span>
      </div>
      <div className="token-reveal-row">
        <code className="token-secret">{minted.token}</code>
        <button type="button" onClick={() => void copyToken()} className="console-btn console-primary">
          {copied ? t("access.tokens.reveal.copied") : t("access.tokens.reveal.copy")}
        </button>
        <button type="button" onClick={onDismiss} className="console-btn">
          {t("access.tokens.reveal.dismiss")}
        </button>
      </div>
      <div className="token-reveal-meta">
        {t.rich("access.tokens.reveal.meta", {
          tenant: <code>{minted.tenant_id}</code>,
          subject: <code>{minted.subject}</code>,
          scopes: <code>{minted.allowed_scopes.join(", ")}</code>,
        })}
      </div>
    </div>
  );
}

// MintForm generates a token. The tenant is filled in from the selection.
function MintForm({
  initialTenant,
  onCancel,
  onMinted,
}: {
  initialTenant?: string;
  onCancel: () => void;
  onMinted: (res: OperatorTokenCreateResult) => Promise<void>;
}) {
  const t = useAccessT();
  const [name, setName] = useState("");
  const [tenantId, setTenantId] = useState(initialTenant ?? "");
  const [subject, setSubject] = useState("");
  const [scopes, setScopes] = useState<string[]>(DEFAULT_SCOPES);
  const [workerShared, setWorkerShared] = useState(false);
  const [busy, setBusy] = useState(false);
  const [formErr, setFormErr] = useState<string | null>(null);

  const toggleScope = (s: string) => {
    setScopes((cur) => (cur.includes(s) ? cur.filter((x) => x !== s) : [...cur, s]));
  };

  const doMint = async (e: React.FormEvent) => {
    e.preventDefault();
    if (busy) return;
    setFormErr(null);
    if (!name.trim() || !tenantId.trim()) {
      setFormErr(t("access.tokens.form.required"));
      return;
    }
    if (scopes.length === 0) {
      setFormErr(t("access.tokens.form.scopeRequired"));
      return;
    }
    setBusy(true);
    try {
      const res = await mintOperatorToken({
        name: name.trim(),
        tenant_id: tenantId.trim(),
        subject: subject.trim() || undefined,
        scopes,
        // Sent only where it can apply; the runtime refuses it on any other set.
        worker_shared: workerShared && scopes.includes(WORKER_SHARED_SCOPE) ? true : undefined,
      });
      await onMinted(res);
    } catch (e) {
      setFormErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: t("access.tokens.title"), onClick: onCancel }, { label: t("access.tokens.form.newCrumb") }]} />
          <form className="console-detail-body token-form" onSubmit={doMint}>
            <div className="token-form-grid">
              <label>
                {t("access.tokens.form.name")}
                <input
                  type="text"
                  value={name}
                  onChange={(e) => setName(e.target.value)}
                  placeholder={NAME_EXAMPLE}
                  pattern="[a-zA-Z0-9_-]{1,64}"
                  title={t("access.tokens.form.pattern")}
                />
              </label>
              <label>
                {t("access.tokens.form.tenant")}
                <input
                  type="text"
                  value={tenantId}
                  onChange={(e) => setTenantId(e.target.value)}
                  placeholder={TENANT_EXAMPLE}
                  pattern="[a-zA-Z0-9_-]{1,64}"
                  title={t("access.tokens.form.pattern")}
                />
              </label>
              <label>
                <span>
                  {t("access.tokens.form.subject")} <span className="optional">{t("access.tokens.form.optional")}</span>
                </span>
                <input
                  type="text"
                  value={subject}
                  onChange={(e) => setSubject(e.target.value)}
                  placeholder={name ? `tok-${name}` : "tok-<name>"}
                  pattern="[a-zA-Z0-9_-]{1,64}"
                  title={t("access.tokens.form.pattern")}
                />
              </label>
            </div>
            <fieldset className="token-scopes">
              <legend>{t("access.tokens.form.scopes")}</legend>
              <p className="settings-muted">
                {t.rich("access.tokens.form.operatorKey", {
                  operatorKey: <code>{"providers:operator-key"}</code>,
                  restriction: <code>{"LOOMCYCLE_OPERATOR_KEY_RESTRICTION=1"}</code>,
                })}
              </p>
              {TOKEN_SCOPES.map((s) => (
                <label key={s} className="scope-check">
                  <input
                    type="checkbox"
                    checked={scopes.includes(s)}
                    onChange={() => toggleScope(s)}
                  />
                  <code>{s}</code>
                </label>
              ))}
              {scopes.includes(WORKER_SHARED_SCOPE) && (
                <label className="scope-check scope-check-wide">
                  <input
                    type="checkbox"
                    checked={workerShared}
                    onChange={(e) => setWorkerShared(e.target.checked)}
                  />
                  {t("access.tokens.form.sharedWorker")}{" "}
                  <span className="settings-muted">{t("access.tokens.form.sharedWorkerHint")}</span>
                </label>
              )}
            </fieldset>
            {formErr && <div className="settings-error">{formErr}</div>}
            <div className="users-form-buttons">
              <button type="submit" className="console-btn console-primary" disabled={busy}>
                {busy ? t("access.tokens.form.working") : t("access.tokens.form.generate")}
              </button>
              <button type="button" className="console-btn" onClick={onCancel} disabled={busy}>
                {t("access.tokens.form.cancel")}
              </button>
            </div>
          </form>
    </div>
  );
}
