import { useCallback, useEffect, useMemo, useState, type FormEvent } from "react";
import { createAclBinding, listAclBindings, listAclDefs, listGroups, retireAclBinding, type AclBinding } from "../../api";
import { bindingState } from "../../lib/aclAccess";
import ErrorNotice from "../ErrorNotice";
import Splitter from "../Splitter";
import { CollapseButton, DetailHeader, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../console/parts";

// BindingsTab — who gets which rule list (/access/bindings): a user, a group, a
// token definition or the whole tenant, optionally until an expiry. Laid out as
// the two-pane console of the other Access pages: on the left every bound rule
// list is a section and its bindings the rows under it; on the right the selected
// binding with Remove in its header, or a list's bindings, or the bind form.
// Removing retires the binding (the server keeps the row for the audit trail).
// Bindings the config declares are listed beside the stored ones, read-only.

const KINDS = ["user", "group", "token", "tenant"] as const;
type Kind = (typeof KINDS)[number];

// bindingKey identifies a binding in a list. A config binding has no
// binding_id, so it is keyed on what it binds; two config bindings differ in
// at least one of these (the config validator refuses an exact duplicate).
export function bindingKey(b: AclBinding): string {
  return b.binding_id ?? [b.source ?? "store", b.acl, b.subject_kind, b.subject_id ?? ""].join("|");
}

export function describeSubject(b: Pick<AclBinding, "subject_kind" | "subject_id">): string {
  return b.subject_kind === "tenant" ? "the whole tenant" : `${b.subject_kind} ${b.subject_id ?? ""}`;
}

// groupBindings sorts the bindings the filter keeps under their rule list: the
// lists by name, each list's bindings by subject kind (in KINDS order), then id.
export function groupBindings(bindings: AclBinding[], q: string): { acl: string; rows: AclBinding[] }[] {
  const t = q.trim().toLowerCase();
  const by = new Map<string, AclBinding[]>();
  for (const b of bindings) {
    if (t && !b.acl.toLowerCase().includes(t) && !(b.subject_id ?? "").toLowerCase().includes(t)) continue;
    const rows = by.get(b.acl) ?? [];
    rows.push(b);
    by.set(b.acl, rows);
  }
  const order = (k: string) => KINDS.indexOf(k as Kind);
  return [...by.entries()]
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([acl, rows]) => ({
      acl,
      rows: rows.sort(
        (x, y) => order(x.subject_kind) - order(y.subject_kind) || (x.subject_id ?? "").localeCompare(y.subject_id ?? ""),
      ),
    }));
}

type Selection = { kind: "binding"; key: string } | { kind: "list"; acl: string } | { kind: "new"; acl?: string } | null;

export default function BindingsTab({ tenant, title }: { tenant?: string; title?: React.ReactNode }) {
  const [bindings, setBindings] = useState<AclBinding[] | null>(null);
  const [includeRetired, setIncludeRetired] = useState(false);
  const [lists, setLists] = useState<string[]>([]);
  const [groups, setGroups] = useState<string[]>([]);
  const [err, setErr] = useState<unknown>(null);
  const [filter, setFilter] = useState("");
  const [closed, setClosed] = useState<ReadonlySet<string>>(new Set());
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.bindings.collapsed.tree");
  const [selection, setSelection] = useState<Selection>(null);

  const refresh = useCallback(async () => {
    setErr(null);
    try {
      const r = await listAclBindings(includeRetired, tenant);
      setBindings(r.bindings ?? []);
    } catch (e) {
      setErr(e);
      setBindings((b) => b ?? []);
    }
  }, [includeRetired, tenant]);

  useEffect(() => {
    void refresh();
  }, [refresh]);

  // Suggestions only: a failure here leaves free-text entry, so it is not an error.
  // The built-in lists are not offered: the resolver binds them by token class
  // and skips a stored binding that names one.
  useEffect(() => {
    listAclDefs(false, tenant)
      .then((r) => setLists((r.acls ?? []).map((a) => a.name)))
      .catch(() => setLists([]));
    listGroups(tenant)
      .then((r) => setGroups((r.groups ?? []).map((g) => g.name)))
      .catch(() => setGroups([]));
  }, [tenant]);

  const grouped = useMemo(() => groupBindings(bindings ?? [], filter), [bindings, filter]);
  const filtering = filter.trim() !== "";
  const selected = selection?.kind === "binding" ? (bindings ?? []).find((b) => bindingKey(b) === selection.key) : undefined;

  // Open on the first binding.
  useEffect(() => {
    if (selection || grouped.length === 0) return;
    setSelection({ kind: "binding", key: bindingKey(grouped[0]!.rows[0]!) });
  }, [grouped, selection]);

  const toggle = (acl: string) =>
    setClosed((cur) => {
      const n = new Set(cur);
      if (n.has(acl)) n.delete(acl);
      else n.add(acl);
      return n;
    });

  const retire = async (b: AclBinding) => {
    if (!b.binding_id || b.source === "config") return;
    if (!confirm(`Remove the binding of "${b.acl}" to ${describeSubject(b)}?`)) return;
    try {
      await retireAclBinding(b.binding_id, tenant);
      if (!includeRetired) setSelection({ kind: "list", acl: b.acl });
      await refresh();
    } catch (e) {
      setErr(e);
    }
  };

  const total = (bindings ?? []).length;
  const tree = (
    <div className="console-pane">
      <div className="console-toolbar">
        <label className="acl-check" title="Show removed bindings too">
          <input type="checkbox" checked={includeRetired} onChange={(e) => setIncludeRetired(e.target.checked)} /> removed
        </label>
        <div className="console-toolbar-actions">
          <button type="button" className="console-btn console-icon-btn" onClick={() => void refresh()} title="Reload the bindings" aria-label="Reload the bindings">
            ↻
          </button>
          <button
            type="button"
            className="console-btn console-primary"
            onClick={() => setSelection({ kind: "new", acl: selection?.kind === "list" ? selection.acl : selected?.acl })}
            title="Bind a rule list"
          >
            + New
          </button>
          <CollapseButton label="binding list" onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-find" role="search">
        <input
          type="search"
          placeholder="filter by list or subject…"
          aria-label="Filter bindings by rule list or subject"
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
        />
      </div>
      <div className="console-tree-box">
        {bindings === null ? (
          <p className="console-tree-note">loading…</p>
        ) : (
          <BindingTree
            grouped={grouped}
            filtering={filtering}
            closed={closed}
            onToggle={toggle}
            selection={selection}
            onSelect={setSelection}
          />
        )}
        {bindings !== null && total === 0 && (
          <p className="console-tree-note">no bindings yet — a rule list does nothing until it is bound</p>
        )}
        {filtering && total > 0 && grouped.length === 0 && (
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
      <NewBinding
        key={selection.acl ?? ""}
        tenant={tenant}
        lists={lists}
        groups={groups}
        initialAcl={selection.acl}
        onCancel={() => setSelection(null)}
        onCreated={async (acl) => {
          await refresh();
          setSelection({ kind: "list", acl });
        }}
      />
    );
  } else if (selected) {
    detail = (
      <BindingDetail
        b={selected}
        onSelectList={() => setSelection({ kind: "list", acl: selected.acl })}
        onRemove={() => void retire(selected)}
      />
    );
  } else if (selection?.kind === "list") {
    const rows = groupBindings(bindings ?? [], "").find((g) => g.acl === selection.acl)?.rows ?? [];
    detail = (
      <div className="console-detail">
        <DetailHeader
          crumbs={[{ label: "Bindings", onClick: () => setSelection(null) }, { label: selection.acl }]}
          actions={
            <button type="button" className="console-primary" onClick={() => setSelection({ kind: "new", acl: selection.acl })}>
              + Bind this list
            </button>
          }
        />
        <div className="console-detail-body">
          <p className="settings-help">
            {rows.length === 0
              ? "This list has no bindings left: it applies to no one."
              : `Bound to ${rows.length} subject${rows.length === 1 ? "" : "s"}. Select one on the left to see or remove it.`}
          </p>
          <ul className="acl-members">
            {rows.map((b) => (
              <li key={bindingKey(b)}>
                <SubjectLabel b={b} /> <span className="settings-muted">— {stateLabel(b)}</span>
              </li>
            ))}
          </ul>
        </div>
      </div>
    );
  } else {
    detail = (
      <div className="console-detail">
        <DetailHeader
          crumbs={[{ label: "Bindings" }]}
          actions={
            <button type="button" className="console-primary" onClick={() => setSelection({ kind: "new" })}>
              + New binding
            </button>
          }
        />
        <div className="console-detail-body">
          <p className="settings-help">
            A binding attaches a rule list to a user, a group, a token definition or the whole tenant, optionally
            until an expiry. A rule list does nothing until it is bound. Removing a binding retires it; the server
            keeps it for the audit trail.
          </p>
        </div>
      </div>
    );
  }

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>Bindings</h2>
        {title}
      </div>
      <ErrorNotice error={err} />
      <Splitter
        className="console-split"
        defaultLeftWidth={300}
        minLeftWidth={220}
        minRightWidth={420}
        storageKey="loomcycle.split.bindings"
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={<PaneRail label="binding list" onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">{detail}</div>
      </Splitter>
    </div>
  );
}

function stateLabel(b: AclBinding, now = Date.now()): string {
  const s = bindingState(b, now);
  return s === "retired" ? "removed" : s;
}

function SubjectLabel({ b }: { b: AclBinding }) {
  return (
    <>
      <span className={"acl-kind acl-kind-" + b.subject_kind}>{b.subject_kind}</span>{" "}
      {b.subject_kind === "tenant" ? <span className="settings-muted">whole tenant</span> : <code>{b.subject_id}</code>}
    </>
  );
}

// BindingTree is the left pane's list: each bound rule list a section, its
// bindings the rows — the subject, and a mark for a config, expired or removed one.
export function BindingTree({
  grouped,
  filtering,
  closed,
  onToggle,
  selection,
  onSelect,
  now = Date.now(),
}: {
  grouped: { acl: string; rows: AclBinding[] }[];
  filtering: boolean;
  closed: ReadonlySet<string>;
  onToggle: (acl: string) => void;
  selection: Selection;
  onSelect: (s: Selection) => void;
  now?: number;
}) {
  return (
    <ul className="etree" role="tree" aria-label="Bindings" onKeyDown={treeKeyDown}>
      {grouped.map(({ acl, rows }) => {
        const listSelected = selection?.kind === "list" && selection.acl === acl;
        return (
          <TreeItem
            key={acl}
            depth={0}
            className="onto-section"
            expandable
            expanded={filtering || !closed.has(acl)}
            onToggle={() => onToggle(acl)}
            selected={listSelected}
            onSelect={() => onSelect({ kind: "list", acl })}
            tabbable={listSelected}
            name={acl}
            count={
              <span className="etree-count" aria-label={`${rows.length} bindings`}>
                {rows.length}
              </span>
            }
          >
            {rows.map((b) => {
              const key = bindingKey(b);
              const state = bindingState(b, now);
              const marks: { text: string; warn?: boolean }[] = [];
              if (b.source === "config") marks.push({ text: "config" });
              if (state === "expired") marks.push({ text: "expired", warn: true });
              if (state === "retired") marks.push({ text: "removed", warn: true });
              else if (b.expires_at && state === "active") marks.push({ text: "expires" });
              const isSel = selection?.kind === "binding" && selection.key === key;
              return (
                <TreeItem
                  key={key}
                  depth={1}
                  expandable={false}
                  expanded={false}
                  onToggle={() => {}}
                  selected={isSel}
                  onSelect={() => onSelect({ kind: "binding", key })}
                  tabbable={isSel}
                  name={b.subject_kind === "tenant" ? "whole tenant" : b.subject_id ?? ""}
                  title={`${acl} → ${describeSubject(b)} — ${stateLabel(b, now)}`}
                  marks={
                    <span className="etree-marks">
                      <span className="console-mark">{b.subject_kind}</span>
                      {marks.map((m) => (
                        <span key={m.text} className={`console-mark${m.warn ? " console-mark-warn" : ""}`}>
                          {m.text}
                        </span>
                      ))}
                    </span>
                  }
                />
              );
            })}
          </TreeItem>
        );
      })}
    </ul>
  );
}

export function BindingDetail({
  b,
  onSelectList,
  onRemove,
  now = Date.now(),
}: {
  b: AclBinding;
  onSelectList: () => void;
  onRemove: () => void;
  now?: number;
}) {
  const state = bindingState(b, now);
  const config = b.source === "config";
  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[{ label: b.acl, onClick: onSelectList }, { label: describeSubject(b) }]}
        actions={
          !config && (
            <button type="button" className="danger" disabled={state === "retired"} onClick={onRemove} title="Retire this binding">
              Remove
            </button>
          )
        }
      />
      <div className="console-detail-body">
        {config && (
          <p className="settings-help">
            <ConfigPill what="binding" /> Declared in the config; change it there.
          </p>
        )}
        <MetaGrid
          rows={[
            ["rule list", <code key="l">{b.acl}</code>],
            ["subject", <SubjectLabel key="s" b={b} />],
            ["expires", b.expires_at ? new Date(b.expires_at).toLocaleString() : "never"],
            [
              "state",
              <span
                key="st"
                className={"status-pill " + (state === "active" ? "status-ok" : state === "expired" ? "status-warn" : "status-retired")}
              >
                {state === "retired" ? "removed" : state}
              </span>,
            ],
            ["removed", b.retired_at ? new Date(b.retired_at).toLocaleString() : null],
            ["created by", config ? "config" : b.created_by || "—"],
            ["created", b.created_at ? new Date(b.created_at).toLocaleString() : null],
            ["binding id", b.binding_id ? <code key="id">{b.binding_id}</code> : null],
          ]}
        />
      </div>
    </div>
  );
}

function NewBinding({
  tenant,
  lists,
  groups,
  initialAcl,
  onCancel,
  onCreated,
}: {
  tenant?: string;
  lists: string[];
  groups: string[];
  initialAcl?: string;
  onCancel: () => void;
  onCreated: (acl: string) => Promise<void>;
}) {
  const [acl, setAcl] = useState(initialAcl ?? "");
  const [kind, setKind] = useState<Kind>("user");
  const [subject, setSubject] = useState("");
  const [expires, setExpires] = useState("");
  const [err, setErr] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const needsSubject = kind !== "tenant";
  const ready = !!acl.trim() && (!needsSubject || !!subject.trim());

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (busy || !ready) return;
    setBusy(true);
    setErr(null);
    try {
      await createAclBinding(
        {
          acl: acl.trim(),
          subject_kind: kind,
          subject_id: needsSubject ? subject.trim() : undefined,
          // datetime-local is the browser's local time; the server wants RFC 3339.
          expires_at: expires ? new Date(expires).toISOString() : undefined,
        },
        tenant,
      );
      await onCreated(acl.trim());
    } catch (e2) {
      setErr(e2);
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: "Bindings", onClick: onCancel }, { label: "new binding" }]} />
      <form className="console-detail-body users-form" onSubmit={submit}>
        <label>
          <span>rule list</span>
          <input type="text" aria-label="rule list" list="acl-list-names" placeholder="rule list" value={acl} onChange={(e) => setAcl(e.target.value)} autoFocus={!initialAcl} />
          <datalist id="acl-list-names">
            {lists.map((l) => (
              <option key={l} value={l} />
            ))}
          </datalist>
        </label>
        <label>
          <span>bind to</span>
          <select aria-label="subject kind" value={kind} onChange={(e) => setKind(e.target.value as Kind)}>
            {KINDS.map((k) => (
              <option key={k} value={k}>
                {k === "tenant" ? "the whole tenant" : k}
              </option>
            ))}
          </select>
        </label>
        {needsSubject && (
          <label>
            <span>{kind === "user" ? "subject" : kind === "group" ? "group name" : "token def id"}</span>
            <input
              type="text"
              aria-label="subject id"
              list={kind === "group" ? "acl-binding-groups" : undefined}
              value={subject}
              onChange={(e) => setSubject(e.target.value)}
              autoFocus={!!initialAcl}
            />
            <datalist id="acl-binding-groups">
              {groups.map((g) => (
                <option key={g} value={g} />
              ))}
            </datalist>
          </label>
        )}
        <label>
          <span>expires (optional)</span>
          <input type="datetime-local" aria-label="expires at" value={expires} onChange={(e) => setExpires(e.target.value)} />
        </label>
        <ErrorNotice error={err} />
        <div className="users-form-buttons">
          <button type="submit" className="console-btn console-primary" disabled={busy || !ready}>
            {busy ? "…" : "Bind"}
          </button>
          <button type="button" className="console-btn" onClick={onCancel} disabled={busy}>
            Cancel
          </button>
        </div>
      </form>
    </div>
  );
}

// ConfigPill marks an entry the config declares: listed, never written here.
export function ConfigPill({ what }: { what: "list" | "group" | "binding" }) {
  return (
    <span
      className="status-pill acl-pill-builtin"
      title={`Declared in the server's config (acls: / groups: / acl_bindings:); change the ${what} there. Read-only here.`}
    >
      config · read-only
    </span>
  );
}
