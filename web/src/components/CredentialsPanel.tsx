import { FormEvent, useCallback, useEffect, useMemo, useState } from "react";
import { useFormat } from "@loomcycle/i18n";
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
import { isCredStoreDisabled, parseAllowedURLs } from "../lib/credentialForm";
import { isOAuthCredential } from "../lib/oauthConnect";
import { useAccessT, type AccessT } from "../i18n/access";
import { AgentCredentialLends } from "./AgentCredentialLends";
import { NewOAuthCredential } from "./NewOAuthCredential";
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
// right with its actions in the header; + New opens the store-a-secret, the OAuth
// or the crypto-key form there. A secret's value, an OAuth client's secret and a
// key's material are write-only: cleared on submit, success or failure, and never
// shown.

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

const SECTIONS: { id: CredentialKind }[] = [{ id: "secret" }, { id: "oauth" }, { id: "crypto" }];

// sectionLabel names a section; "OAuth" is a protocol name, never translated.
function sectionLabel(t: AccessT, id: CredentialKind): string {
  if (id === "oauth") return "OAuth";
  return id === "secret" ? t("access.credentials.section.secret") : t("access.credentials.section.crypto");
}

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
  | { kind: "new-oauth" }
  | { kind: "new-key" }
  | null;

export function CredentialsPanel({ userOnly = false }: { userOnly?: boolean }) {
  const t = useAccessT();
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
    const vars = { scope: r._scope, name: r.name };
    const question = isCryptoKey(r)
      ? t("access.credentials.confirmDelete.crypto", vars)
      : isOAuthCredential(r)
        ? t("access.credentials.confirmDelete.oauth", vars)
        : t("access.credentials.confirmDelete.secret", vars);
    if (!confirm(question)) return;
    setErr(null);
    setFlash(null);
    try {
      await deleteCredential({ scope: r._scope, name: r.name });
      setSelection({ kind: "section", id: kindOf(r) });
      setFlash(t("access.credentials.flash.deleted", { scope: r._scope, name: r.name }));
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
          {t("access.credentials.count", { count: total })}
        </span>
        <div className="console-toolbar-actions">
          <button type="button" className="console-btn console-icon-btn" onClick={() => void refresh()} title={t("access.credentials.reload")} aria-label={t("access.credentials.reload")}>
            ↻
          </button>
          <NewMenu
            onSecret={() => select({ kind: "new-secret" })}
            onOAuth={() => select({ kind: "new-oauth" })}
            onKey={() => select({ kind: "new-key" })}
          />
          <CollapseButton label={t("access.credentials.listPane")} onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-find" role="search">
        <input
          type="search"
          placeholder={t("access.credentials.filter.placeholder")}
          aria-label={t("access.credentials.filter.label")}
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
        />
      </div>
      <div className="console-tree-box">
        <ul className="etree" role="tree" aria-label={t("access.credentials.tree")} onKeyDown={treeKeyDown}>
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
                name={sectionLabel(t, sec.id)}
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
                          {r.expired && <span className="console-mark console-mark-warn">{t("access.credentials.mark.expired")}</span>}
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
        {loaded && total === 0 && !disabled && <p className="console-tree-note">{t("access.credentials.none")}</p>}
        {filtering && total > 0 && SECTIONS.every((s) => groups[s.id].length === 0) && (
          <p className="console-tree-note" role="status">
            {t("access.credentials.noMatch")}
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
          setFlash(t("access.credentials.flash.stored", { scope, name }));
          setDisabled(false);
          await reloadChanged();
          setSelection({ kind: "item", key: `${scope}/${name}` });
        }}
        onDisabled={() => setDisabled(true)}
      />
    );
  } else if (selection?.kind === "new-oauth") {
    detail = (
      <NewOAuthCredential
        userOnly={userOnly}
        onCancel={() => select(null)}
        onCreated={async (scope, name) => {
          setFlash(t("access.credentials.flash.stored", { scope, name }));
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
    const title = userOnly ? t("access.credentials.titleMine") : t("access.credentials.title");
    detail = (
      <div className="console-detail">
        <DetailHeader
          crumbs={
            sec
              ? [{ label: title, onClick: () => select(null) }, { label: sectionLabel(t, sec.id) }]
              : [{ label: title }]
          }
          actions={
            <>
              <button type="button" className="console-primary" onClick={() => select({ kind: "new-secret" })}>
                {t("access.credentials.add.secret")}
              </button>
              <button type="button" onClick={() => select({ kind: "new-oauth" })}>
                {t("access.credentials.add.oauth")}
              </button>
              <button type="button" onClick={() => select({ kind: "new-key" })}>
                {t("access.credentials.add.key")}
              </button>
            </>
          }
        />
        <div className="console-detail-body">
          <About userOnly={userOnly} section={sec?.id} />
          {!userOnly && !sec && <AgentCredentialLends />}
        </div>
      </div>
    );
  }

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>{userOnly ? t("access.credentials.titleMine") : t("access.credentials.title")}</h2>
        <span className="settings-muted">
          {userOnly ? t("access.credentials.subtitleMine") : t("access.credentials.subtitle")}
        </span>
      </div>
      {disabled && (
        <div className="settings-error">
          {t.rich("access.credentials.disabled", { env: <code>{"LOOMCYCLE_SECRET_KEY"}</code> })}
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
        leftRail={<PaneRail label={t("access.credentials.listPane")} onExpand={() => setTreeHidden(false)} />}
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

// NewMenu is the toolbar's + New: a secret, an OAuth connection or a crypto key.
function NewMenu({ onSecret, onOAuth, onKey }: { onSecret: () => void; onOAuth: () => void; onKey: () => void }) {
  const t = useAccessT();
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
        {t("access.credentials.new")}
      </button>
      {open && (
        <div className="console-menu-list" role="menu">
          <button type="button" role="menuitem" onClick={() => (setOpen(false), onSecret())}>
            {t("access.credentials.new.secret")}
          </button>
          <button type="button" role="menuitem" onClick={() => (setOpen(false), onOAuth())}>
            {t("access.credentials.new.oauth")}
          </button>
          <button type="button" role="menuitem" onClick={() => (setOpen(false), onKey())}>
            {t("access.credentials.new.key")}
          </button>
        </div>
      )}
    </div>
  );
}

function About({ userOnly, section }: { userOnly: boolean; section?: CredentialKind }) {
  const t = useAccessT();
  if (section === "crypto") return <CryptoAbout />;
  if (section === "oauth") {
    return (
      <p className="settings-help">
        {t.rich("access.credentials.about.oauth", { ref: <code>{"$oauth:<name>"}</code> })}
      </p>
    );
  }
  return (
    <>
      <p className="settings-help">
        {userOnly
          ? t.rich("access.credentials.about.mine", {
              ref: <code>{"$cred:<name>"}</code>,
              your: <em>{t("access.credentials.about.your")}</em>,
            })
          : t.rich("access.credentials.about.tenant", {
              ref: <code>{"$cred:<name>"}</code>,
              example1: <code>{"ANTHROPIC_API_KEY"}</code>,
              example2: <code>{"BRAVE_API_KEY"}</code>,
              tenant: <strong>{"tenant"}</strong>,
              user: <strong>{"user"}</strong>,
            })}
      </p>
      {!section && <CryptoAbout />}
    </>
  );
}

function CryptoAbout() {
  const t = useAccessT();
  return (
    <p className="settings-help">
      {t.rich("access.credentials.about.crypto", { generate: <strong>{t("access.credentials.about.generate")}</strong> })}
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
  const t = useAccessT();
  const fmt = useFormat();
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
    runKeyOp(t("access.credentials.flash.rotated", { name: r.name }), () => rotateCryptoKey({ scope: r._scope, name: r.name }));

  const onRetire = () => {
    const n = parseMinVersion(r, minText);
    if (n === null) return;
    if (!confirm(retireWarning(r, n, t))) return;
    void runKeyOp(t("access.credentials.flash.retired", { name: r.name, version: n }), async () => {
      await setCryptoKeyMinVersion({ scope: r._scope, name: r.name, min_version: n });
    });
  };

  const onDeleteVersion = (version: number) => {
    if (
      !confirm(t("access.credentials.confirmDeleteVersion", { version, name: r.name }))
    ) {
      return;
    }
    void runKeyOp(t("access.credentials.flash.versionDeleted", { name: r.name, version }), () => deleteCryptoKeyVersion({ scope: r._scope, name: r.name, version }));
  };

  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[{ label: sectionLabel(t, kind), onClick: onSelectSection }, { label: r.name }]}
        actions={
          <>
            {kind === "secret" && (
              <button type="button" onClick={onReplace} title={t("access.credentials.replace.title")}>
                {t("access.credentials.replace")}
              </button>
            )}
            {acts?.rotate && (
              <button
                type="button"
                onClick={() => void onRotate()}
                disabled={busy}
                title={t("access.credentials.rotate.title")}
              >
                {t("access.credentials.rotate")}
              </button>
            )}
            <button type="button" className="danger" onClick={onDelete} disabled={busy}>
              {t("access.credentials.delete")}
            </button>
          </>
        }
      />
      <div className="console-detail-body">
        <MetaGrid
          rows={[
            [t("access.credentials.meta.reference"), <code key="ref">{kind === "oauth" ? `$oauth:${r.name}` : kind === "crypto" ? r.name : `$cred:${r.name}`}</code>],
            [t("access.credentials.meta.scope"), userOnly ? null : r._scope],
            [
              t("access.credentials.meta.kind"),
              crypto
                ? t("access.credentials.kind.crypto", { type: r.key_type ?? "?" })
                : kind === "oauth"
                  ? "OAuth"
                  : t("access.credentials.kind.secret"),
            ],
            [t("access.credentials.meta.keyHeldBy"), crypto && r.key_backend ? r.key_backend : null],
            [
              t("access.credentials.meta.sentTo"),
              r.allowed_urls
                ? r.allowed_urls.length === 0
                  ? t("access.credentials.sentTo.nowhere")
                  : r.allowed_urls.join(", ")
                : kind === "secret"
                  ? t("access.credentials.sentTo.anywhere")
                  : null,
            ],
            [t("access.credentials.meta.username"), r.username ?? null],
            [t("access.credentials.meta.lendTo"), r.lend_to && r.lend_to.length > 0 ? r.lend_to.join(", ") : null],
            [
              r.expired ? t("access.credentials.meta.expired") : t("access.credentials.meta.expires"),
              r.expires_at ? fmt.dateTime(r.expires_at) : null,
            ],
            [t("access.credentials.meta.status"), r.status ?? null],
            [t("access.credentials.meta.created"), r.created_at ? fmt.dateTime(r.created_at) : null],
            [t("access.credentials.meta.updated"), r.updated_at ? fmt.dateTime(r.updated_at) : null],
          ]}
        />
        {kind === "oauth" && <OAuthConnect meta={r} scope={r._scope} onChanged={onOAuthChanged} />}
        {crypto && (
          <>
            <div className="console-section-label">{t("access.credentials.versions")}</div>
            <CryptoKeyDetails r={r} />
            <div className="console-section-label">{t("access.credentials.retireBelow")}</div>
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
                  aria-label={t("access.credentials.retireBelow.label", { lo: bounds.lo, hi: bounds.hi })}
                  title={t("access.credentials.retireBelow.title", { lo: bounds.lo, hi: bounds.hi })}
                />
                <button type="submit" className="ghost-btn danger" disabled={busy || newMin === null}>
                  {t("access.credentials.retire")}
                </button>
              </form>
            ) : (
              <p className="settings-muted">
                {t("access.credentials.nothingToRetire")}
              </p>
            )}
            <p className="settings-help">
              <strong>{t("access.credentials.warning")}</strong>{" "}
              {newMin !== null ? retireWarning(r, newMin, t) : t("access.credentials.warning.default")}
            </p>
            <div className="console-section-label">{t("access.credentials.retiredVersions")}</div>
            {!acts || acts.deletableVersions.length === 0 ? (
              <p className="settings-muted">{t("access.credentials.noRetiredVersions")}</p>
            ) : (
              <div className="cred-versions">
                {acts.deletableVersions.map((v) => (
                  <button
                    key={v}
                    type="button"
                    className="ghost-btn danger"
                    onClick={() => onDeleteVersion(v)}
                    disabled={busy}
                    title={t("access.credentials.deleteVersion.title")}
                  >
                    {t("access.credentials.deleteVersion", { version: v })}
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
  const t = useAccessT();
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
      <DetailHeader
        crumbs={[
          { label: t("access.credentials.section.secret"), onClick: onCancel },
          { label: replacing ? t("access.credentials.newValueFor", { name: initialName }) : t("access.credentials.storeSecret") },
        ]}
      />
      <form className="console-detail-body users-form cred-form" onSubmit={onCreate}>
        <label>
          <span>{t("access.credentials.field.name")}</span>
          <input
            type="text"
            list="cred-key-names"
            placeholder={t("access.credentials.field.example", { example: userOnly ? "TELEGRAM_BOT_TOKEN" : "ANTHROPIC_API_KEY" })}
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
          <span>{t("access.credentials.field.value")}</span>
          <input
            type="password"
            value={value}
            onChange={(e) => setValue(e.target.value)}
            autoComplete="new-password"
            autoFocus={replacing}
          />
        </label>
        <label title={t("access.credentials.field.allowedUrls.title")}>
          <span>{t("access.credentials.field.allowedUrls")}</span>
          <input type="text" value={allowedURLs} onChange={(e) => setAllowedURLs(e.target.value)} autoComplete="off" spellCheck={false} />
        </label>
        <label title={t("access.credentials.field.username.title")}>
          <span>{t("access.credentials.field.username")}</span>
          <input type="text" value={username} onChange={(e) => setUsername(e.target.value)} autoComplete="off" spellCheck={false} />
        </label>
        {!userOnly && (
          <label>
            <span>{t("access.credentials.field.scope")}</span>
            <select value={scope} onChange={(e) => setScope(e.target.value as CredentialScope)} disabled={replacing} title={t("access.credentials.field.scope.title")}>
              <option value="tenant">{t("access.credentials.scope.tenant")}</option>
              <option value="user">{t("access.credentials.scope.user")}</option>
            </select>
          </label>
        )}
        {replacing && <p className="settings-help">{t("access.credentials.replacingHelp")}</p>}
        {err && <div className="settings-error">{err}</div>}
        <div className="users-form-buttons">
          <button type="submit" className="console-btn console-primary" disabled={busy || !name.trim() || !value}>
            {busy
              ? t("access.credentials.storing")
              : replacing
                ? t("access.credentials.replaceValue")
                : t("access.credentials.store")}
          </button>
          <button type="button" className="console-btn" onClick={onCancel} disabled={busy}>
            {t("access.credentials.cancel")}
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
  const t = useAccessT();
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
      setErr(t("access.credentials.key.badExpiry"));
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
      const what = { scope: useScope, type: keyType, name: created };
      await onCreated(
        useScope,
        created,
        keyImport ? t("access.credentials.key.flash.imported", what) : t("access.credentials.key.flash.generated", what),
      );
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
      <DetailHeader
        crumbs={[
          { label: t("access.credentials.section.crypto"), onClick: onCancel },
          { label: keyImport ? t("access.credentials.key.import") : t("access.credentials.key.generate") },
        ]}
      />
      <form className="console-detail-body users-form cred-form" onSubmit={onCreateKey}>
        <CryptoAbout />
        <label>
          <span>{t("access.credentials.key.name")}</span>
          <input
            type="text"
            placeholder={t("access.credentials.field.example", { example: "invoice-signing" })}
            value={keyName}
            onChange={(e) => setKeyName(e.target.value)}
            autoComplete="off"
            spellCheck={false}
            autoFocus
          />
        </label>
        <label>
          <span>{t("access.credentials.key.type")}</span>
          <select value={keyType} onChange={(e) => setKeyType(e.target.value as CryptoKeyType)}>
            {CRYPTO_KEY_TYPES.map((kt) => (
              <option key={kt} value={kt}>
                {kt}
              </option>
            ))}
          </select>
        </label>
        <label>
          <span>{t("access.credentials.key.expiry")}</span>
          <input type="datetime-local" value={keyExpiry} onChange={(e) => setKeyExpiry(e.target.value)} aria-label={t("access.credentials.key.expiry.label")} />
        </label>
        {!userOnly && (
          <label>
            <span>{t("access.credentials.field.scope")}</span>
            <select value={keyScope} onChange={(e) => setKeyScope(e.target.value as CredentialScope)} title={t("access.credentials.field.scope.title")}>
              <option value="tenant">{t("access.credentials.scope.tenant")}</option>
              <option value="user">{t("access.credentials.scope.user")}</option>
            </select>
          </label>
        )}
        {keyImport && (
          <>
            <label>
              <span>{t("access.credentials.key.material")}</span>
              <input type="password" value={keyValue} onChange={(e) => setKeyValue(e.target.value)} autoComplete="new-password" />
            </label>
            <label>
              <span>{t("access.credentials.key.encoding")}</span>
              <select
                value={keyEncoding}
                onChange={(e) => setKeyEncoding(e.target.value)}
                title={t("access.credentials.key.encoding.title")}
              >
                <option value="">{t("access.credentials.key.encoding.default")}</option>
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
            {keyBusy
              ? keyImport
                ? t("access.credentials.key.importing")
                : t("access.credentials.key.generating")
              : keyImport
                ? t("access.credentials.key.importKey")
                : t("access.credentials.key.generateKey")}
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
            {keyImport ? t("access.credentials.key.generateInstead") : t("access.credentials.key.importExisting")}
          </button>
          <button type="button" className="console-btn" onClick={onCancel} disabled={keyBusy}>
            {t("access.credentials.cancel")}
          </button>
        </div>
      </form>
    </div>
  );
}

// CryptoKeyDetails is a crypto key's name-cell detail: the badge with its type,
// current/min version, expiry, and the compact version list (retired marked).
function CryptoKeyDetails({ r }: { r: CredentialMeta }) {
  const t = useAccessT();
  const fmt = useFormat();
  return (
    <>
      {" "}
      <span className="status-pill status-ok" title={t("access.credentials.key.pill.title")}>
        {t("access.credentials.kind.crypto", { type: r.key_type ?? "?" })}
      </span>
      {r.quantum_vulnerable && (
        <>
          {" "}
          <span className="status-pill status-warn" title={t("access.credentials.key.quantum.title")}>
            {t("access.credentials.key.quantum")}
          </span>
        </>
      )}
      <div className="settings-muted">
        {versionSummary(r, t)}
        {r.expires_at &&
          ` · ${
            r.expired
              ? t("access.credentials.key.expiredAt", { date: fmt.dateTime(r.expires_at) })
              : t("access.credentials.key.expiresAt", { date: fmt.dateTime(r.expires_at) })
          }`}
      </div>
      <div className="settings-muted">
        {versionChips(r).map((c) => (
          <span key={c.label}>
            <span
              className={`status-pill${c.retired ? " status-retired" : c.current ? " status-ok" : ""}`}
              title={
                c.retired
                  ? t("access.credentials.key.chip.retired.title")
                  : c.current
                    ? t("access.credentials.key.chip.current.title")
                    : t("access.credentials.key.chip.live.title")
              }
            >
              {c.label}
              {c.retired
                ? ` ${t("access.credentials.key.chip.retired")}`
                : c.current
                  ? ` ${t("access.credentials.key.chip.current")}`
                  : ""}
            </span>{" "}
          </span>
        ))}
      </div>
    </>
  );
}
