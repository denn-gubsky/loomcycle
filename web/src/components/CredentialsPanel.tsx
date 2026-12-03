import { FormEvent, useCallback, useEffect, useMemo, useState } from "react";
import {
  CredentialMeta,
  CredentialScope,
  createCredential,
  deleteCredential,
  deleteCryptoKeyVersion,
  generateCryptoKey,
  importCryptoKey,
  listCredentials,
  rotateCryptoKey,
  setCryptoKeyMinVersion,
} from "../api";
import {
  CRYPTO_KEY_ENCODINGS,
  CRYPTO_KEY_TYPES,
  CryptoKeyType,
  cryptoKeyActions,
  expiryToRFC3339,
  isCryptoKey,
  minVersionBounds,
  parseMinVersion,
  refusalText,
  retireWarning,
  versionChips,
  versionSummary,
} from "../lib/cryptoKeys";
import { isOAuthCredential } from "../lib/oauthConnect";
import { OAuthConnect } from "./OAuthConnect";
import { CREDENTIALS_CHANGED } from "./OAuthReauthBanner";
import Splitter from "./Splitter";
import { CollapseButton, DetailHeader, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "./console/parts";

// CredentialsPanel is the shared RFC AR credential UI, used in two places:
//   - the tenant credentials page (full: tenant + user scopes, a scope selector);
//   - the standalone "My Credentials" page (userOnly: the caller's own scope=user
//     tokens, no scope selector), which RFC CN opens to every user login incl.
//     isolated substrate:user users.
// Keeping it one component means the operator and user surfaces cannot drift.
//
// Laid out as the two-pane console of the other pages: the credentials on the
// left in sections by kind (secrets, OAuth, crypto keys); the selected one on the
// right with its actions in the header; + New opens the store-a-secret or the
// crypto-key form there. A secret's value and a key's material are write-only:
// cleared on submit, success or failure, and never shown.

// isCredStoreDisabled detects the fail-closed error surfaced when the operator
// hasn't set LOOMCYCLE_SECRET_KEY (the inline backend is off). The server returns
// the tool's error text verbatim inside the 422 envelope, so we match its markers.
function isCredStoreDisabled(msg: string): boolean {
  return (
    msg.includes("LOOMCYCLE_SECRET_KEY") ||
    msg.includes("no credential engine") ||
    msg.includes("disabled")
  );
}

// CredentialRow is a metadata row tagged with the scope it was listed under.
type CredentialRow = CredentialMeta & { _scope: CredentialScope };

function rowKey(r: CredentialRow): string {
  return `${r._scope}/${r.name}`;
}

// well-known provider/tool key env-var names (mirror docs/CREDENTIALS.md);
// free-form custom names (e.g. $cred: labels) are still allowed.
const KNOWN_KEY_NAMES = [
  "ANTHROPIC_API_KEY",
  "OPENAI_API_KEY",
  "DEEPSEEK_API_KEY",
  "GEMINI_API_KEY",
  "OLLAMA_API_KEY",
  // Web-search providers (RFC BB).
  "BRAVE_API_KEY",
  "SERPER_API_KEY",
  "EXA_API_KEY",
  "TAVILY_API_KEY",
];

export type CredentialKind = "secret" | "oauth" | "crypto";

export function kindOf(r: CredentialMeta): CredentialKind {
  if (isCryptoKey(r)) return "crypto";
  if (isOAuthCredential(r)) return "oauth";
  return "secret";
}

const SECTIONS: { id: CredentialKind; label: string }[] = [
  { id: "secret", label: "secrets" },
  { id: "oauth", label: "OAuth" },
  { id: "crypto", label: "crypto keys" },
];

// groupCredentials sorts the credentials the filter keeps into their kind, each
// by name then scope.
export function groupCredentials<T extends CredentialMeta & { _scope: CredentialScope }>(
  rows: T[],
  q: string,
): Record<CredentialKind, T[]> {
  const t = q.trim().toLowerCase();
  const out: Record<CredentialKind, T[]> = { secret: [], oauth: [], crypto: [] };
  for (const r of rows) if (t === "" || r.name.toLowerCase().includes(t)) out[kindOf(r)].push(r);
  for (const k of Object.keys(out) as CredentialKind[]) {
    out[k].sort((a, b) => a.name.localeCompare(b.name) || a._scope.localeCompare(b._scope));
  }
  return out;
}

type Selection =
  | { kind: "item"; key: string }
  | { kind: "section"; id: CredentialKind }
  | { kind: "new-secret"; name?: string; scope?: CredentialScope }
  | { kind: "new-key" }
  | null;

export function CredentialsPanel({ userOnly = false }: { userOnly?: boolean }) {
  const [rows, setRows] = useState<CredentialRow[]>([]);
  const [loaded, setLoaded] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const [disabled, setDisabled] = useState(false);
  const [flash, setFlash] = useState<string | null>(null);
  const [filter, setFilter] = useState("");
  const [closed, setClosed] = useState<ReadonlySet<CredentialKind>>(new Set());
  const [treeHidden, setTreeHidden] = usePersistedFlag(
    userOnly ? "loomcycle.mycredentials.collapsed.tree" : "loomcycle.credentials.collapsed.tree",
  );
  const [selection, setSelection] = useState<Selection>(null);

  const refresh = useCallback(async () => {
    setErr(null);
    try {
      if (userOnly) {
        // Only the caller's own subject — a user login can only address scope=user
        // (the server confines an isolated caller to it anyway).
        const u = await listCredentials("user");
        setRows((u.credentials ?? []).map((c) => ({ ...c, _scope: "user" as const })));
      } else {
        // List BOTH scopes so the operator sees tenant-shared + own-user
        // credentials together. list returns metadata only, never a value.
        const [t, u] = await Promise.all([listCredentials("tenant"), listCredentials("user")]);
        setRows([
          ...(t.credentials ?? []).map((c) => ({ ...c, _scope: "tenant" as const })),
          ...(u.credentials ?? []).map((c) => ({ ...c, _scope: "user" as const })),
        ]);
      }
      setDisabled(false);
    } catch (e) {
      const msg = e instanceof Error ? e.message : String(e);
      if (isCredStoreDisabled(msg)) setDisabled(true);
      else setErr(msg);
    } finally {
      setLoaded(true);
    }
  }, [userOnly]);

  useEffect(() => {
    void refresh();
  }, [refresh]);

  // reloadChanged reloads the list after a credential changed here, and tells the
  // needs-reauth banner to read again.
  const reloadChanged = useCallback(async () => {
    await refresh();
    window.dispatchEvent(new Event(CREDENTIALS_CHANGED));
  }, [refresh]);

  const groups = useMemo(() => groupCredentials(rows, filter), [rows, filter]);
  const filtering = filter.trim() !== "";
  const selected = selection?.kind === "item" ? rows.find((r) => rowKey(r) === selection.key) : undefined;

  // Open on the first credential.
  useEffect(() => {
    if (selection || rows.length === 0) return;
    const first = SECTIONS.flatMap((s) => groups[s.id])[0];
    if (first) setSelection({ kind: "item", key: rowKey(first) });
  }, [rows, groups, selection]);

  const toggle = (id: CredentialKind) =>
    setClosed((cur) => {
      const n = new Set(cur);
      if (n.has(id)) n.delete(id);
      else n.add(id);
      return n;
    });

  const select = (s: Selection) => {
    setFlash(null);
    setErr(null);
    setSelection(s);
  };

  const onDelete = async (r: CredentialRow) => {
    const question = isCryptoKey(r)
      ? `Delete the ${r._scope} crypto key "${r.name}"? Its material is destroyed — anything still encrypted or signed with it can never be decrypted or verified again. (The server refuses while any version is unretired.)`
      : isOAuthCredential(r)
        ? `Delete the ${r._scope} OAuth credential "${r.name}"? Its grant is revoked first, and anything referencing $oauth:${r.name} will stop resolving.`
        : `Delete the ${r._scope} credential "${r.name}"? Anything referencing $cred:${r.name} will stop resolving.`;
    if (!confirm(question)) return;
    setErr(null);
    setFlash(null);
    try {
      await deleteCredential({ scope: r._scope, name: r.name });
      setSelection({ kind: "section", id: kindOf(r) });
      setFlash(`deleted ${r._scope} credential "${r.name}"`);
      await reloadChanged();
    } catch (e) {
      // A refused crypto-key delete explains itself (which version is still
      // unretired); show the server's own text.
      setErr(refusalText(e instanceof Error ? e.message : String(e)));
    }
  };

  const total = rows.length;
  const tree = (
    <div className="console-pane">
      <div className="console-toolbar">
        <span className="console-tree-count">
          {total} credential{total === 1 ? "" : "s"}
        </span>
        <div className="console-toolbar-actions">
          <button type="button" className="console-btn console-icon-btn" onClick={() => void refresh()} title="Reload the credentials" aria-label="Reload the credentials">
            ↻
          </button>
          <NewMenu onSecret={() => select({ kind: "new-secret" })} onKey={() => select({ kind: "new-key" })} />
          <CollapseButton label="credential list" onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-find" role="search">
        <input
          type="search"
          placeholder="filter by name…"
          aria-label="Filter credentials by name"
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
        />
      </div>
      <div className="console-tree-box">
        <ul className="etree" role="tree" aria-label="Credentials" onKeyDown={treeKeyDown}>
          {SECTIONS.map((sec) => {
            const list = groups[sec.id];
            if (list.length === 0) return null;
            const secSelected = selection?.kind === "section" && selection.id === sec.id;
            return (
              <TreeItem
                key={sec.id}
                depth={0}
                className="onto-section"
                expandable
                expanded={filtering || !closed.has(sec.id)}
                onToggle={() => toggle(sec.id)}
                selected={secSelected}
                onSelect={() => select({ kind: "section", id: sec.id })}
                tabbable={secSelected}
                name={sec.label}
                count={<span className="etree-count">{list.length}</span>}
              >
                {list.map((r) => {
                  const k = rowKey(r);
                  const isSel = selection?.kind === "item" && selection.key === k;
                  return (
                    <TreeItem
                      key={k}
                      depth={1}
                      expandable={false}
                      expanded={false}
                      onToggle={() => {}}
                      selected={isSel}
                      onSelect={() => select({ kind: "item", key: k })}
                      tabbable={isSel}
                      name={r.name}
                      marks={
                        <span className="etree-marks">
                          {!userOnly && <span className="console-mark">{r._scope}</span>}
                          {r.expired && <span className="console-mark console-mark-warn">expired</span>}
                          {r.oauth?.state && r.oauth.state !== "connected" && (
                            <span className="console-mark console-mark-warn">{r.oauth.state}</span>
                          )}
                        </span>
                      }
                      count={isCryptoKey(r) ? <span className="etree-count">{r.key_type}</span> : undefined}
                    />
                  );
                })}
              </TreeItem>
            );
          })}
        </ul>
        {loaded && total === 0 && !disabled && <p className="console-tree-note">no credentials stored</p>}
        {filtering && total > 0 && SECTIONS.every((s) => groups[s.id].length === 0) && (
          <p className="console-tree-note" role="status">
            nothing matches the filter
          </p>
        )}
      </div>
    </div>
  );

  let detail;
  if (selection?.kind === "new-secret") {
    detail = (
      <NewSecret
        key={`${selection.scope ?? ""}/${selection.name ?? ""}`}
        userOnly={userOnly}
        initialName={selection.name}
        initialScope={selection.scope}
        onCancel={() => select(null)}
        onStored={async (scope, name) => {
          setFlash(`stored ${scope} credential "${name}"`);
          setDisabled(false);
          await reloadChanged();
          setSelection({ kind: "item", key: `${scope}/${name}` });
        }}
        onDisabled={() => setDisabled(true)}
      />
    );
  } else if (selection?.kind === "new-key") {
    detail = (
      <NewCryptoKey
        userOnly={userOnly}
        onCancel={() => select(null)}
        onCreated={async (scope, name, what) => {
          setFlash(what);
          setDisabled(false);
          await refresh();
          setSelection({ kind: "item", key: `${scope}/${name}` });
        }}
        onDisabled={() => setDisabled(true)}
      />
    );
  } else if (selected) {
    detail = (
      <CredentialDetail
        key={rowKey(selected)}
        r={selected}
        userOnly={userOnly}
        onSelectSection={() => select({ kind: "section", id: kindOf(selected) })}
        onDelete={() => void onDelete(selected)}
        onReplace={() => select({ kind: "new-secret", name: selected.name, scope: selected._scope })}
        onChanged={async (msg) => {
          setFlash(msg);
          await refresh();
        }}
        onOAuthChanged={() => void reloadChanged()}
        onError={(m) => setErr(m)}
      />
    );
  } else {
    const sec = selection?.kind === "section" ? SECTIONS.find((s) => s.id === selection.id) : undefined;
    detail = (
      <div className="console-detail">
        <DetailHeader
          crumbs={
            sec
              ? [{ label: userOnly ? "My Credentials" : "Credentials", onClick: () => select(null) }, { label: sec.label }]
              : [{ label: userOnly ? "My Credentials" : "Credentials" }]
          }
          actions={
            <>
              <button type="button" className="console-primary" onClick={() => select({ kind: "new-secret" })}>
                + Store a secret
              </button>
              <button type="button" onClick={() => select({ kind: "new-key" })}>
                + Crypto key
              </button>
            </>
          }
        />
        <div className="console-detail-body">
          <About userOnly={userOnly} section={sec?.id} />
        </div>
      </div>
    );
  }

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>{userOnly ? "My Credentials" : "Credentials"}</h2>
        <span className="settings-muted">
          {userOnly ? "your own encrypted tokens — private to you" : "encrypted credentials for this tenant — values are write-only"}
        </span>
      </div>
      {disabled && (
        <div className="settings-error">
          The credential store is disabled. The operator must set <code>LOOMCYCLE_SECRET_KEY</code> to enable
          encrypted credential storage.
        </div>
      )}
      <Splitter
        className="console-split"
        defaultLeftWidth={300}
        minLeftWidth={220}
        minRightWidth={460}
        storageKey={userOnly ? "loomcycle.split.mycredentials" : "loomcycle.split.credentials"}
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={<PaneRail label="credential list" onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">
          {(err || flash) && (
            <div className="cred-notes">
              {err && <div className="settings-error">{err}</div>}
              {flash && <div className="settings-flash">{flash}</div>}
            </div>
          )}
          {detail}
        </div>
      </Splitter>
    </div>
  );
}

// NewMenu is the toolbar's + New: a secret or a crypto key.
function NewMenu({ onSecret, onKey }: { onSecret: () => void; onKey: () => void }) {
  const [open, setOpen] = useState(false);
  return (
    <div className="console-menu" onBlur={(e) => !e.currentTarget.contains(e.relatedTarget as Node) && setOpen(false)}>
      <button
        type="button"
        className="console-btn console-primary"
        aria-haspopup="menu"
        aria-expanded={open}
        onClick={() => setOpen(!open)}
        onKeyDown={(e) => e.key === "Escape" && setOpen(false)}
      >
        + New
      </button>
      {open && (
        <div className="console-menu-list" role="menu">
          <button type="button" role="menuitem" onClick={() => (setOpen(false), onSecret())}>
            Store a secret
          </button>
          <button type="button" role="menuitem" onClick={() => (setOpen(false), onKey())}>
            Crypto key
          </button>
        </div>
      )}
    </div>
  );
}

function About({ userOnly, section }: { userOnly: boolean; section?: CredentialKind }) {
  if (section === "crypto") return <CryptoAbout />;
  if (section === "oauth") {
    return (
      <p className="settings-help">
        OAuth credentials hold a grant from another service, connected from here and referenced as{" "}
        <code>$oauth:&lt;name&gt;</code>; the runtime refreshes the token and binds it server-side.
      </p>
    );
  }
  return (
    <>
      <p className="settings-help">
        {userOnly ? (
          <>
            Your own encrypted API tokens (RFC AR). A stored secret is referenced elsewhere as{" "}
            <code>$cred:&lt;name&gt;</code> — e.g. a per-user Slack or Telegram bot token an agent uses to publish
            to <em>your</em> channel — and the runtime binds it server-side, so the value is never shown again after
            you save it. These are private to your own subject; no one else, not even a tenant operator, can read
            them.
          </>
        ) : (
          <>
            Encrypted API credentials for this tenant (RFC AR). A stored secret is referenced elsewhere as{" "}
            <code>$cred:&lt;name&gt;</code> in an MCP server&apos;s env or headers, and the runtime binds it
            server-side — the value is never shown again after you save it. Naming one after a provider key env-var
            (e.g. <code>ANTHROPIC_API_KEY</code>, <code>BRAVE_API_KEY</code>) overrides the operator&apos;s key for
            this tenant&apos;s runs (RFC AR / AX). <strong>tenant</strong> scope is shared across the tenant;{" "}
            <strong>user</strong> scope is private to your own subject (per-user tokens, e.g. a personal Telegram bot
            token).
          </>
        )}
      </p>
      {!section && <CryptoAbout />}
    </>
  );
}

function CryptoAbout() {
  return (
    <p className="settings-help">
      A crypto key is used by agents through the Crypto tool to encrypt, sign or make one-time codes — it is never
      sent anywhere and its material is never shown, not even once. <strong>Generate</strong> makes a key on the
      server that nobody ever sees; import existing material only when you must match a key that already exists
      elsewhere.
    </p>
  );
}

// CredentialDetail is one credential: Delete in the header (and Replace value for
// a secret, Rotate for a crypto key); its metadata; an OAuth credential's connect
// controls; a crypto key's versions, retire-below and retired-version deletes.
function CredentialDetail({
  r,
  userOnly,
  onSelectSection,
  onDelete,
  onReplace,
  onChanged,
  onOAuthChanged,
  onError,
}: {
  r: CredentialRow;
  userOnly: boolean;
  onSelectSection: () => void;
  onDelete: () => void;
  onReplace: () => void;
  onChanged: (msg: string) => Promise<void>;
  onOAuthChanged: () => void;
  onError: (msg: string) => void;
}) {
  const kind = kindOf(r);
  const crypto = kind === "crypto";
  const acts = crypto ? cryptoKeyActions(r) : undefined;
  const bounds = crypto ? minVersionBounds(r) : null;
  const [minText, setMinText] = useState(bounds ? String(bounds.lo) : "");
  const [busy, setBusy] = useState(false);
  const newMin = crypto ? parseMinVersion(r, minText) : null;

  const runKeyOp = async (done: string, op: () => Promise<unknown>) => {
    setBusy(true);
    try {
      await op();
      await onChanged(done);
    } catch (e) {
      onError(refusalText(e instanceof Error ? e.message : String(e)));
    } finally {
      setBusy(false);
    }
  };

  const onRotate = () =>
    runKeyOp(`rotated "${r.name}" — a new current version`, () => rotateCryptoKey({ scope: r._scope, name: r.name }));

  const onRetire = () => {
    const n = parseMinVersion(r, minText);
    if (n === null) return;
    if (!confirm(retireWarning(r, n))) return;
    void runKeyOp(`"${r.name}": versions below v${n} retired`, async () => {
      await setCryptoKeyMinVersion({ scope: r._scope, name: r.name, min_version: n });
    });
  };

  const onDeleteVersion = (version: number) => {
    if (
      !confirm(
        `Delete version ${version} of the crypto key "${r.name}"? Its material is destroyed — anything still encrypted or signed with it can never be decrypted or verified again.`,
      )
    ) {
      return;
    }
    void runKeyOp(`"${r.name}": version ${version} deleted`, () => deleteCryptoKeyVersion({ scope: r._scope, name: r.name, version }));
  };

  const sec = SECTIONS.find((s) => s.id === kind)!;
  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[{ label: sec.label, onClick: onSelectSection }, { label: r.name }]}
        actions={
          <>
            {kind === "secret" && (
              <button type="button" onClick={onReplace} title="Store a new value under this name (the old one is replaced)">
                Replace value…
              </button>
            )}
            {acts?.rotate && (
              <button
                type="button"
                onClick={() => void onRotate()}
                disabled={busy}
                title="add a new current version, generated on the server; older versions keep decrypting until retired"
              >
                Rotate
              </button>
            )}
            <button type="button" className="danger" onClick={onDelete} disabled={busy}>
              Delete
            </button>
          </>
        }
      />
      <div className="console-detail-body">
        <MetaGrid
          rows={[
            ["reference", <code key="ref">{kind === "oauth" ? `$oauth:${r.name}` : kind === "crypto" ? r.name : `$cred:${r.name}`}</code>],
            ["scope", userOnly ? null : r._scope],
            ["kind", crypto ? `crypto key · ${r.key_type ?? "?"}` : kind === "oauth" ? "OAuth" : "secret"],
            ["key held by", crypto && r.key_backend ? r.key_backend : null],
            ["sent to", r.allowed_urls ? (r.allowed_urls.length === 0 ? "nowhere" : r.allowed_urls.join(", ")) : kind === "secret" ? "anywhere it is referenced" : null],
            ["username", r.username ?? null],
            [
              r.expired ? "expired" : "expires",
              r.expires_at ? new Date(r.expires_at).toLocaleString() : null,
            ],
            ["status", r.status ?? null],
            ["created", r.created_at ? new Date(r.created_at).toLocaleString() : null],
            ["updated", r.updated_at ? new Date(r.updated_at).toLocaleString() : null],
          ]}
        />
        {kind === "oauth" && <OAuthConnect meta={r} scope={r._scope} onChanged={onOAuthChanged} />}
        {crypto && (
          <>
            <div className="console-section-label">versions</div>
            <CryptoKeyDetails r={r} />
            <div className="console-section-label">retire versions below…</div>
            {acts?.retire && bounds ? (
              <form
                className="acl-form-row"
                onSubmit={(e) => {
                  e.preventDefault();
                  onRetire();
                }}
              >
                <input
                  type="number"
                  min={bounds.lo}
                  max={bounds.hi}
                  step={1}
                  value={minText}
                  onChange={(e) => setMinText(e.target.value)}
                  aria-label={`new min_version (${bounds.lo}–${bounds.hi})`}
                  title={`new min_version, ${bounds.lo}–${bounds.hi}: every version below it is retired`}
                />
                <button type="submit" className="ghost-btn danger" disabled={busy || newMin === null}>
                  Retire
                </button>
              </form>
            ) : (
              <p className="settings-muted">
                Nothing to retire: only the current version is in use. Rotate first to add a newer version.
              </p>
            )}
            <p className="settings-help">
              <strong>Warning:</strong>{" "}
              {newMin !== null
                ? retireWarning(r, newMin)
                : "Anything encrypted or signed with a retired version stops decrypting or verifying unless it is rewrapped to a newer version first. min_version can only be raised."}
            </p>
            <div className="console-section-label">retired versions</div>
            {!acts || acts.deletableVersions.length === 0 ? (
              <p className="settings-muted">no retired versions.</p>
            ) : (
              <div className="cred-versions">
                {acts.deletableVersions.map((v) => (
                  <button
                    key={v}
                    type="button"
                    className="ghost-btn danger"
                    onClick={() => onDeleteVersion(v)}
                    disabled={busy}
                    title="destroy this retired version's material"
                  >
                    Delete v{v}
                  </button>
                ))}
              </div>
            )}
          </>
        )}
      </div>
    </div>
  );
}

// NewSecret stores a secret. The value is write-only: cleared on submit, success
// or failure, and never re-displayed. Opened from a secret ("Replace value…"), the
// name and scope are filled in, and storing replaces the value.
function NewSecret({
  userOnly,
  initialName,
  initialScope,
  onCancel,
  onStored,
  onDisabled,
}: {
  userOnly: boolean;
  initialName?: string;
  initialScope?: CredentialScope;
  onCancel: () => void;
  onStored: (scope: CredentialScope, name: string) => Promise<void>;
  onDisabled: () => void;
}) {
  const [name, setName] = useState(initialName ?? "");
  const [value, setValue] = useState("");
  // Optional URL restriction, as typed: comma- or space-separated https URLs, or
  // the word "none" for a value that is sent nowhere.
  const [allowedURLs, setAllowedURLs] = useState("");
  // Optional user name sent with the value (basic auth for a git source).
  const [username, setUsername] = useState("");
  const [scope, setScope] = useState<CredentialScope>(userOnly ? "user" : initialScope ?? "tenant");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const replacing = !!initialName;

  const onCreate = async (e: FormEvent) => {
    e.preventDefault();
    if (busy || !name.trim() || !value) return;
    setBusy(true);
    setErr(null);
    const created = name.trim();
    const useScope: CredentialScope = userOnly ? "user" : scope;
    try {
      await createCredential({
        scope: useScope,
        name: created,
        value,
        ...parseAllowedURLs(allowedURLs),
        ...(username.trim() ? { username: username.trim() } : {}),
      });
      setValue(""); // clear the secret immediately
      await onStored(useScope, created);
    } catch (e2) {
      setValue(""); // clear the secret even on failure — never retained
      const msg = e2 instanceof Error ? e2.message : String(e2);
      if (isCredStoreDisabled(msg)) onDisabled();
      else setErr(msg);
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: "secrets", onClick: onCancel }, { label: replacing ? `new value for ${initialName}` : "store a secret" }]} />
      <form className="console-detail-body users-form cred-form" onSubmit={onCreate}>
        <label>
          <span>name</span>
          <input
            type="text"
            list="cred-key-names"
            placeholder={userOnly ? "e.g. TELEGRAM_BOT_TOKEN" : "e.g. ANTHROPIC_API_KEY"}
            value={name}
            onChange={(e) => setName(e.target.value)}
            autoComplete="off"
            spellCheck={false}
            disabled={replacing}
            autoFocus={!replacing}
          />
          <datalist id="cred-key-names">
            {KNOWN_KEY_NAMES.map((n) => (
              <option key={n} value={n} />
            ))}
          </datalist>
        </label>
        <label>
          <span>value — write-only, never shown again</span>
          <input
            type="password"
            value={value}
            onChange={(e) => setValue(e.target.value)}
            autoComplete="new-password"
            autoFocus={replacing}
          />
        </label>
        <label
          title={
            "https URLs this value may be sent to, separated by commas. " +
            "Type none for a value that is never sent anywhere. " +
            "Left empty: no restriction, or the stored one is kept on a rotation. " +
            "A restricted credential is used only where the destination is covered " +
            "(an MCP server's or a hook's header, a remote peer, a git source), never as a provider key."
          }
        >
          <span>allowed URLs (optional) — comma-separated https URLs, or none</span>
          <input type="text" value={allowedURLs} onChange={(e) => setAllowedURLs(e.target.value)} autoComplete="off" spellCheck={false} />
        </label>
        <label
          title={
            "The user name sent with the value where a destination takes one " +
            "(HTTP basic auth for a git source). Left empty: none, or the stored one is kept on a rotation."
          }
        >
          <span>username (optional) — sent with the value, e.g. for a git source</span>
          <input type="text" value={username} onChange={(e) => setUsername(e.target.value)} autoComplete="off" spellCheck={false} />
        </label>
        {!userOnly && (
          <label>
            <span>scope</span>
            <select value={scope} onChange={(e) => setScope(e.target.value as CredentialScope)} disabled={replacing} title="tenant = shared; user = your own subject">
              <option value="tenant">tenant — shared across the tenant</option>
              <option value="user">user — your own subject</option>
            </select>
          </label>
        )}
        {replacing && <p className="settings-help">Left empty, the allowed URLs and username keep their stored values.</p>}
        {err && <div className="settings-error">{err}</div>}
        <div className="users-form-buttons">
          <button type="submit" className="console-btn console-primary" disabled={busy || !name.trim() || !value}>
            {busy ? "Storing…" : replacing ? "Replace value" : "Store"}
          </button>
          <button type="button" className="console-btn" onClick={onCancel} disabled={busy}>
            Cancel
          </button>
        </div>
      </form>
    </div>
  );
}

// NewCryptoKey generates (the default: the server makes a key nobody ever sees) or
// imports a crypto key. Imported material is write-only like a secret's value.
function NewCryptoKey({
  userOnly,
  onCancel,
  onCreated,
  onDisabled,
}: {
  userOnly: boolean;
  onCancel: () => void;
  onCreated: (scope: CredentialScope, name: string, what: string) => Promise<void>;
  onDisabled: () => void;
}) {
  const [keyName, setKeyName] = useState("");
  const [keyType, setKeyType] = useState<CryptoKeyType>("aes-256-gcm");
  const [keyExpiry, setKeyExpiry] = useState("");
  const [keyScope, setKeyScope] = useState<CredentialScope>(userOnly ? "user" : "tenant");
  const [keyImport, setKeyImport] = useState(false);
  const [keyValue, setKeyValue] = useState("");
  const [keyEncoding, setKeyEncoding] = useState("");
  const [keyBusy, setKeyBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);

  const onCreateKey = async (e: FormEvent) => {
    e.preventDefault();
    if (keyBusy || !keyName.trim() || (keyImport && !keyValue)) return;
    const expires = expiryToRFC3339(keyExpiry);
    if (expires === null) {
      setKeyValue(""); // never retained, even on a refusal
      setErr("expiry is not a valid date and time");
      return;
    }
    setKeyBusy(true);
    setErr(null);
    const created = keyName.trim();
    const useScope: CredentialScope = userOnly ? "user" : keyScope;
    const base = {
      scope: useScope,
      name: created,
      key_type: keyType,
      ...(expires ? { expires_at: expires } : {}),
    };
    try {
      if (keyImport) {
        await importCryptoKey({ ...base, value: keyValue, ...(keyEncoding ? { key_encoding: keyEncoding } : {}) });
      } else {
        await generateCryptoKey(base);
      }
      setKeyValue(""); // clear the key material immediately
      await onCreated(useScope, created, `${keyImport ? "imported" : "generated"} ${useScope} ${keyType} crypto key "${created}"`);
    } catch (e2) {
      setKeyValue(""); // clear the key material even on failure — never retained
      const msg = e2 instanceof Error ? e2.message : String(e2);
      if (isCredStoreDisabled(msg)) onDisabled();
      else setErr(refusalText(msg));
    } finally {
      setKeyBusy(false);
    }
  };

  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: "crypto keys", onClick: onCancel }, { label: keyImport ? "import a key" : "generate a key" }]} />
      <form className="console-detail-body users-form cred-form" onSubmit={onCreateKey}>
        <CryptoAbout />
        <label>
          <span>key name</span>
          <input
            type="text"
            placeholder="e.g. invoice-signing"
            value={keyName}
            onChange={(e) => setKeyName(e.target.value)}
            autoComplete="off"
            spellCheck={false}
            autoFocus
          />
        </label>
        <label>
          <span>type — fixed for the key&rsquo;s lifetime</span>
          <select value={keyType} onChange={(e) => setKeyType(e.target.value as CryptoKeyType)}>
            {CRYPTO_KEY_TYPES.map((t) => (
              <option key={t} value={t}>
                {t}
              </option>
            ))}
          </select>
        </label>
        <label>
          <span>expiry (optional) — left empty, the key does not expire</span>
          <input type="datetime-local" value={keyExpiry} onChange={(e) => setKeyExpiry(e.target.value)} aria-label="expiry (optional)" />
        </label>
        {!userOnly && (
          <label>
            <span>scope</span>
            <select value={keyScope} onChange={(e) => setKeyScope(e.target.value as CredentialScope)} title="tenant = shared; user = your own subject">
              <option value="tenant">tenant — shared across the tenant</option>
              <option value="user">user — your own subject</option>
            </select>
          </label>
        )}
        {keyImport && (
          <>
            <label>
              <span>key material — write-only, never shown</span>
              <input type="password" value={keyValue} onChange={(e) => setKeyValue(e.target.value)} autoComplete="new-password" />
            </label>
            <label>
              <span>encoding</span>
              <select
                value={keyEncoding}
                onChange={(e) => setKeyEncoding(e.target.value)}
                title="how the material is written; default: base64 for symmetric keys, base32 for totp, pem for ed25519 / ecdsa-p256"
              >
                <option value="">default</option>
                {CRYPTO_KEY_ENCODINGS.map((enc) => (
                  <option key={enc} value={enc}>
                    {enc}
                  </option>
                ))}
              </select>
            </label>
          </>
        )}
        {err && <div className="settings-error">{err}</div>}
        <div className="users-form-buttons">
          <button type="submit" className="console-btn console-primary" disabled={keyBusy || !keyName.trim() || (keyImport && !keyValue)}>
            {keyBusy ? (keyImport ? "Importing…" : "Generating…") : keyImport ? "Import key" : "Generate key"}
          </button>
          <button
            type="button"
            className="console-btn"
            onClick={() => {
              setKeyImport(!keyImport);
              setKeyValue(""); // switching away never keeps typed material
            }}
            disabled={keyBusy}
          >
            {keyImport ? "Generate instead" : "Import existing key…"}
          </button>
          <button type="button" className="console-btn" onClick={onCancel} disabled={keyBusy}>
            Cancel
          </button>
        </div>
      </form>
    </div>
  );
}

// CryptoKeyDetails is a crypto key's name-cell detail: the badge with its type,
// current/min version, expiry, and the compact version list (retired marked).
function CryptoKeyDetails({ r }: { r: CredentialMeta }) {
  return (
    <>
      {" "}
      <span
        className="status-pill status-ok"
        title="crypto key — its material is never shown"
      >
        crypto key · {r.key_type ?? "?"}
      </span>
      <div className="settings-muted">
        {versionSummary(r)}
        {r.expires_at &&
          ` · ${r.expired ? "expired" : "expires"} ${new Date(r.expires_at).toLocaleString()}`}
      </div>
      <div className="settings-muted">
        {versionChips(r).map((c) => (
          <span key={c.label}>
            <span
              className={`status-pill${c.retired ? " status-retired" : c.current ? " status-ok" : ""}`}
              title={
                c.retired
                  ? "retired — no longer decrypts or verifies"
                  : c.current
                    ? "current — used for new data"
                    : "still decrypts and verifies"
              }
            >
              {c.label}
              {c.retired ? " retired" : c.current ? " current" : ""}
            </span>{" "}
          </span>
        ))}
      </div>
    </>
  );
}

// parseAllowedURLs turns the form's text into the request field. Empty text
// sends no field at all, which the server reads as "no restriction" for a new
// credential and "keep what it has" for an existing one. "none" sends an
// empty list: the value is sent nowhere.
function parseAllowedURLs(text: string): { allowed_urls?: string[] } {
  const t = text.trim();
  if (!t) return {};
  if (t.toLowerCase() === "none") return { allowed_urls: [] };
  return { allowed_urls: t.split(/[\s,]+/).filter(Boolean) };
}
