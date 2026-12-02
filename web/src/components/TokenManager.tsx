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
  const selected = selection?.kind === "token" ? names.find((t) => tokenKey(t) === selection.key) : undefined;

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

  const doRotate = async (t: OperatorTokenNameSummary) => {
    if (busy || !t.current_def_id) return;
    if (!confirm(`Rotate token "${t.name}" of tenant "${t.tenant_id}"? The current secret keeps working during the grace window, then stops. A fresh secret is shown once.`)) {
      return;
    }
    setBusy(true);
    setActionErr(null);
    try {
      const res = await rotateOperatorToken(t.current_def_id);
      setMinted(res);
      await refresh();
    } catch (e) {
      setActionErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  const doRetire = async (t: OperatorTokenNameSummary) => {
    if (busy || !t.current_def_id) return;
    if (!confirm(`Retire token "${t.name}" of tenant "${t.tenant_id}"? Its secret stops authenticating immediately. This cannot be undone (mint a new token to replace it).`)) {
      return;
    }
    setBusy(true);
    setActionErr(null);
    try {
      await retireOperatorToken(t.current_def_id);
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
          {names.length} token{names.length === 1 ? "" : "s"}
        </span>
        <div className="console-toolbar-actions">
          <button type="button" className="console-btn console-icon-btn" onClick={() => void refresh()} title="Reload the tokens" aria-label="Reload the tokens">
            ↻
          </button>
          <button
            type="button"
            className="console-btn console-primary"
            onClick={() => setSelection({ kind: "new", tenant: selection?.kind === "tenant" ? selection.tenant : selected?.tenant_id })}
            title="Generate a token"
          >
            + New
          </button>
          <CollapseButton label="token list" onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-find" role="search">
        <input
          type="search"
          placeholder="filter by name, tenant or subject…"
          aria-label="Filter tokens by name, tenant or subject"
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
        />
      </div>
      <div className="console-tree-box">
        {loading && names.length === 0 ? (
          <p className="console-tree-note">loading…</p>
        ) : (
          <ul className="etree" role="tree" aria-label="Tokens" onKeyDown={treeKeyDown}>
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
                  name={tenant || "(shared)"}
                  title={`tenant ${tenant || "(shared)"}`}
                  count={
                    <span className="etree-count" aria-label={`${rows.length} tokens`}>
                      {rows.length}
                    </span>
                  }
                >
                  {rows.map((t) => {
                    const key = tokenKey(t);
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
                        name={t.name}
                        title={`${t.name} — subject ${t.subject}${t.has_current ? "" : " — retired"}`}
                        marks={
                          <span className="etree-marks">
                            {!t.has_current && <span className="console-mark console-mark-warn">retired</span>}
                            {t.token_count > 1 && <span className="console-mark">{t.token_count} versions</span>}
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
        {!loading && names.length === 0 && <p className="console-tree-note">no tokens minted yet</p>}
        {filtering && names.length > 0 && grouped.length === 0 && (
          <p className="console-tree-note" role="status">
            nothing matches the filter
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
            { label: selected.tenant_id || "(shared)", onClick: () => setSelection({ kind: "tenant", tenant: selected.tenant_id }) },
            { label: selected.name },
          ]}
          actions={
            <>
              <button
                type="button"
                onClick={() => void doRotate(selected)}
                disabled={busy || !selected.current_def_id}
                title="Mint a fresh secret; the current one keeps working during the grace window"
              >
                Rotate
              </button>
              <button
                type="button"
                className="danger"
                onClick={() => void doRetire(selected)}
                disabled={busy || !selected.current_def_id}
                title="Stop the secret authenticating now"
              >
                Retire
              </button>
            </>
          }
        />
        <div className="console-detail-body">
          {actionErr && <div className="settings-error">{actionErr}</div>}
          <MetaGrid
            rows={[
              ["name", <code key="n">{selected.name}</code>],
              ["tenant", <code key="t">{selected.tenant_id || "(shared)"}</code>],
              ["subject", <code key="s">{selected.subject}</code>],
              [
                "status",
                selected.has_current ? (
                  <span key="st" className="status-pill status-ok">active</span>
                ) : (
                  <span key="st" className="status-pill status-retired">retired</span>
                ),
              ],
              ["versions", String(selected.token_count)],
              ["current def id", selected.current_def_id ? <code key="d">{selected.current_def_id}</code> : null],
              ["updated", <time key="u" dateTime={selected.last_updated}>{new Date(selected.last_updated).toLocaleString()}</time>],
            ]}
          />
          {!selected.has_current && (
            <p className="settings-help">This token is retired: its secret no longer authenticates. Mint a new one to replace it.</p>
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
              ? [{ label: "Tokens", onClick: () => setSelection(null) }, { label: tenant || "(shared)" }]
              : [{ label: "Tokens" }]
          }
          actions={
            <button type="button" className="console-primary" onClick={() => setSelection({ kind: "new", tenant })}>
              + New token
            </button>
          }
        />
        <div className="console-detail-body">
          {tenant !== undefined && (
            <p className="settings-help">
              {rows.length} token{rows.length === 1 ? "" : "s"} in this tenant, {rows.filter((r) => r.has_current).length} active.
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
        <h2>Tokens</h2>
        <span className="settings-muted">operator tokens — admin only</span>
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
        leftRail={<PaneRail label="token list" onExpand={() => setTreeHidden(false)} />}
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
  return (
    <>
      <p className="settings-help">
        Mint per-principal bearer tokens (RFC L). Each binds an authoritative <code>tenant</code> +{" "}
        <code>subject</code> + scopes. A <code>substrate:tenant</code> token gives a downstream service full power
        within its own tenant. The secret is shown <strong>once</strong> and never retrievable again.
      </p>
      <p className="settings-help">
        <strong>Admin tokens are CLI-only.</strong> The UI cannot mint a <code>substrate:admin</code> token on
        purpose: doing so disables the <code>LOOMCYCLE_AUTH_TOKEN</code> login (the no-lockout migration gate) and
        the show-once secret is lost in the logout — a guaranteed lockout. Create admin tokens from the CLI, which
        prints the new token so you keep access:{" "}
        <code>loomcycle operator-token create --tenant default --scopes substrate:admin --name &lt;name&gt;</code>.
      </p>
    </>
  );
}

// TokenReveal shows a just-minted or just-rotated secret once, at the top of the
// detail pane, until the operator dismisses it.
function TokenReveal({ minted, onDismiss }: { minted: OperatorTokenCreateResult; onDismiss: () => void }) {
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
        <strong>New token for &ldquo;{minted.name}&rdquo;</strong>
        <span className="token-reveal-warn">{minted.warning}</span>
      </div>
      <div className="token-reveal-row">
        <code className="token-secret">{minted.token}</code>
        <button type="button" onClick={() => void copyToken()} className="console-btn console-primary">
          {copied ? "copied ✓" : "copy"}
        </button>
        <button type="button" onClick={onDismiss} className="console-btn">
          dismiss
        </button>
      </div>
      <div className="token-reveal-meta">
        tenant <code>{minted.tenant_id}</code> · subject <code>{minted.subject}</code> · scopes{" "}
        <code>{minted.allowed_scopes.join(", ")}</code>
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
      setFormErr("name and tenant are required");
      return;
    }
    if (scopes.length === 0) {
      setFormErr("select at least one scope");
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
      <DetailHeader crumbs={[{ label: "Tokens", onClick: onCancel }, { label: "new token" }]} />
          <form className="console-detail-body token-form" onSubmit={doMint}>
            <div className="token-form-grid">
              <label>
                name
                <input
                  type="text"
                  value={name}
                  onChange={(e) => setName(e.target.value)}
                  placeholder="jobember-prod"
                  pattern="[a-zA-Z0-9_-]{1,64}"
                  title="letters, digits, _ and - (1–64 chars)"
                />
              </label>
              <label>
                tenant
                <input
                  type="text"
                  value={tenantId}
                  onChange={(e) => setTenantId(e.target.value)}
                  placeholder="jobember"
                  pattern="[a-zA-Z0-9_-]{1,64}"
                  title="letters, digits, _ and - (1–64 chars)"
                />
              </label>
              <label>
                <span>
                  subject <span className="optional">(optional)</span>
                </span>
                <input
                  type="text"
                  value={subject}
                  onChange={(e) => setSubject(e.target.value)}
                  placeholder={name ? `tok-${name}` : "tok-<name>"}
                  pattern="[a-zA-Z0-9_-]{1,64}"
                  title="letters, digits, _ and - (1–64 chars)"
                />
              </label>
            </div>
            <fieldset className="token-scopes">
              <legend>scopes</legend>
              <p className="settings-muted">
                <code>providers:operator-key</code> lets the token spend the operator's
                provider API keys. It only bites when the deployment runs{" "}
                <code>LOOMCYCLE_OPERATOR_KEY_RESTRICTION=1</code>: omit it on a granular
                token to force that tenant to bring its own key (an RFC AR credential).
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
                  shared worker <span className="settings-muted">— serves every tenant, not only this token's</span>
                </label>
              )}
            </fieldset>
            {formErr && <div className="settings-error">{formErr}</div>}
            <div className="users-form-buttons">
              <button type="submit" className="console-btn console-primary" disabled={busy}>
                {busy ? "Working…" : "Generate token"}
              </button>
              <button type="button" className="console-btn" onClick={onCancel} disabled={busy}>
                Cancel
              </button>
            </div>
          </form>
    </div>
  );
}
