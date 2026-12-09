import { useCallback, useEffect, useMemo, useState, type FormEvent } from "react";
import { createAclBinding, listAclBindings, listAclDefs, listGroups, retireAclBinding, type AclBinding, type GroupRow } from "../../api";
import { bindingState } from "../../lib/aclAccess";
import ErrorNotice from "../ErrorNotice";
import Splitter from "../Splitter";
import { CollapseButton, DetailHeader, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../console/parts";
import { useFormat } from "@loomcycle/i18n";
import { englishAccessT, useAccessT, type AccessT } from "../../i18n/access";
import { kindLabel } from "./labels";

// BindingsTab — who gets which rule list (/access/bindings): a user, a group, a
// token definition or the whole tenant, optionally until an expiry. Laid out as
// the two-pane console of the other Access pages: on the left every bound rule
// list is a section and its bindings the rows under it; on the right the selected
// binding with Remove in its header, or a list's bindings, or the bind form.
// Removing retires the binding (the server keeps the row for the audit trail).
// Bindings the config declares are listed beside the stored ones, read-only.

const KINDS = ["user", "group", "token", "tenant"] as const;
type Kind = (typeof KINDS)[number];

// RFC HT D1: except_groups is taken on a tenant or group binding only, at most
// MAX_EXCEPT_GROUPS names (authz.MaxExceptGroups on the server).
export const MAX_EXCEPT_GROUPS = 16;
export function takesExceptGroups(kind: string): boolean {
  return kind === "tenant" || kind === "group";
}

// bindingKey identifies a binding in a list. A config binding has no
// binding_id, so it is keyed on what it binds; two config bindings differ in
// at least one of these (the config validator refuses an exact duplicate).
export function bindingKey(b: AclBinding): string {
  return b.binding_id ?? [b.source ?? "store", b.acl, b.subject_kind, b.subject_id ?? ""].join("|");
}

export function describeSubject(b: Pick<AclBinding, "subject_kind" | "subject_id">, t: AccessT = englishAccessT): string {
  return b.subject_kind === "tenant"
    ? t("access.acl.bindings.theWholeTenant")
    : t("access.acl.bindings.subject", { kind: kindLabel(t, b.subject_kind), id: b.subject_id ?? "" });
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
  const t = useAccessT();
  const [bindings, setBindings] = useState<AclBinding[] | null>(null);
  const [includeRetired, setIncludeRetired] = useState(false);
  const [lists, setLists] = useState<string[]>([]);
  const [groups, setGroups] = useState<GroupRow[]>([]);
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
      .then((r) => setGroups(r.groups ?? []))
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
    if (!confirm(t("access.acl.bindings.confirmRemove", { acl: b.acl, subject: describeSubject(b, t) }))) return;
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
        <label className="acl-check" title={t("access.acl.bindings.removedTitle")}>
          <input type="checkbox" checked={includeRetired} onChange={(e) => setIncludeRetired(e.target.checked)} />{" "}
          {t("access.acl.bindings.removed")}
        </label>
        <div className="console-toolbar-actions">
          <button type="button" className="console-btn console-icon-btn" onClick={() => void refresh()}
            title={t("access.acl.bindings.reload")}
            aria-label={t("access.acl.bindings.reload")}
          >
            ↻
          </button>
          <button
            type="button"
            className="console-btn console-primary"
            onClick={() => setSelection({ kind: "new", acl: selection?.kind === "list" ? selection.acl : selected?.acl })}
            title={t("access.acl.bindings.newTitle")}
          >
            {t("access.acl.common.new")}
          </button>
          <CollapseButton label={t("access.acl.bindings.pane")} onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-find" role="search">
        <input
          type="search"
          placeholder={t("access.acl.bindings.filterPlaceholder")}
          aria-label={t("access.acl.bindings.filterAria")}
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
        />
      </div>
      <div className="console-tree-box">
        {bindings === null ? (
          <p className="console-tree-note">{t("access.acl.common.loading")}</p>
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
          <p className="console-tree-note">{t("access.acl.bindings.empty")}</p>
        )}
        {filtering && total > 0 && grouped.length === 0 && (
          <p className="console-tree-note" role="status">
            {t("access.acl.common.noMatch")}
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
          crumbs={[{ label: t("access.acl.bindings.title"), onClick: () => setSelection(null) }, { label: selection.acl }]}
          actions={
            <button type="button" className="console-primary" onClick={() => setSelection({ kind: "new", acl: selection.acl })}>
              {t("access.acl.bindings.bindThis")}
            </button>
          }
        />
        <div className="console-detail-body">
          <p className="settings-help">
            {rows.length === 0 ? t("access.acl.bindings.noneLeft") : t("access.acl.bindings.boundTo", { count: rows.length })}
          </p>
          <ul className="acl-members">
            {rows.map((b) => (
              <li key={bindingKey(b)}>
                <SubjectLabel b={b} /> <span className="settings-muted">— {stateLabel(t, b)}</span>
                {b.except_groups?.length ? (
                  <span className="settings-muted">
                    {" — "}
                    {t("access.acl.bindings.exceptList", { groups: b.except_groups.join(", ") })}
                  </span>
                ) : null}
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
          crumbs={[{ label: t("access.acl.bindings.title") }]}
          actions={
            <button type="button" className="console-primary" onClick={() => setSelection({ kind: "new" })}>
              {t("access.acl.bindings.newBinding")}
            </button>
          }
        />
        <div className="console-detail-body">
          <p className="settings-help">{t("access.acl.bindings.help")}</p>
        </div>
      </div>
    );
  }

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>{t("access.acl.bindings.title")}</h2>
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
        leftRail={<PaneRail label={t("access.acl.bindings.pane")} onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">{detail}</div>
      </Splitter>
    </div>
  );
}

function stateLabel(t: AccessT, b: AclBinding, now = Date.now()): string {
  const s = bindingState(b, now);
  return s === "retired" ? t("access.acl.state.removed") : s === "expired" ? t("access.acl.state.expired") : t("access.acl.state.active");
}

function SubjectLabel({ b }: { b: AclBinding }) {
  const t = useAccessT();
  return (
    <>
      <span className={"acl-kind acl-kind-" + b.subject_kind}>{kindLabel(t, b.subject_kind)}</span>{" "}
      {b.subject_kind === "tenant" ? (
        <span className="settings-muted">{t("access.acl.bindings.wholeTenant")}</span>
      ) : (
        <code>{b.subject_id}</code>
      )}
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
  const t = useAccessT();
  return (
    <ul className="etree" role="tree" aria-label={t("access.acl.bindings.treeAria")} onKeyDown={treeKeyDown}>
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
              <span className="etree-count" aria-label={t("access.acl.bindings.count", { count: rows.length })}>
                {rows.length}
              </span>
            }
          >
            {rows.map((b) => {
              const key = bindingKey(b);
              const state = bindingState(b, now);
              const marks: { text: string; warn?: boolean }[] = [];
              if (b.source === "config") marks.push({ text: t("access.acl.common.config") });
              if (b.except_groups?.length) marks.push({ text: t("access.acl.bindings.exceptMark", { count: b.except_groups.length }) });
              if (state === "expired") marks.push({ text: t("access.acl.state.expired"), warn: true });
              if (state === "retired") marks.push({ text: t("access.acl.state.removed"), warn: true });
              else if (b.expires_at && state === "active") marks.push({ text: t("access.acl.state.expires") });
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
                  name={b.subject_kind === "tenant" ? t("access.acl.bindings.wholeTenant") : b.subject_id ?? ""}
                  title={t("access.acl.bindings.rowTitle", { acl, subject: describeSubject(b, t), state: stateLabel(t, b, now) })}
                  marks={
                    <span className="etree-marks">
                      <span className="console-mark">{kindLabel(t, b.subject_kind)}</span>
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
  const t = useAccessT();
  const fmt = useFormat();
  const state = bindingState(b, now);
  const config = b.source === "config";
  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[{ label: b.acl, onClick: onSelectList }, { label: describeSubject(b, t) }]}
        actions={
          !config && (
            <button type="button" className="danger" disabled={state === "retired"} onClick={onRemove} title={t("access.acl.bindings.retireTitle")}>
              {t("access.acl.common.remove")}
            </button>
          )
        }
      />
      <div className="console-detail-body">
        {config && (
          <p className="settings-help">
            <ConfigPill what="binding" /> {t("access.acl.bindings.configNote")}
          </p>
        )}
        <MetaGrid
          rows={[
            [t("access.acl.bindings.ruleList"), <code key="l">{b.acl}</code>],
            [t("access.acl.bindings.subjectLabel"), <SubjectLabel key="s" b={b} />],
            [
              t("access.acl.bindings.exceptGroups"),
              b.except_groups?.length ? <code key="x">{b.except_groups.join(", ")}</code> : null,
            ],
            [t("access.acl.bindings.expires"), b.expires_at ? fmt.dateTime(b.expires_at) : t("access.acl.common.never")],
            [
              t("access.acl.bindings.state"),
              <span
                key="st"
                className={"status-pill " + (state === "active" ? "status-ok" : state === "expired" ? "status-warn" : "status-retired")}
              >
                {stateLabel(t, b, now)}
              </span>,
            ],
            [t("access.acl.bindings.removedAt"), b.retired_at ? fmt.dateTime(b.retired_at) : null],
            [t("access.acl.bindings.createdBy"), config ? t("access.acl.common.config") : b.created_by || "—"],
            [t("access.acl.bindings.created"), b.created_at ? fmt.dateTime(b.created_at) : null],
            [t("access.acl.bindings.bindingId"), b.binding_id ? <code key="id">{b.binding_id}</code> : null],
          ]}
        />
      </div>
    </div>
  );
}

export function NewBinding({
  tenant,
  lists,
  groups,
  initialAcl,
  onCancel,
  onCreated,
}: {
  tenant?: string;
  lists: string[];
  groups: GroupRow[];
  initialAcl?: string;
  onCancel: () => void;
  onCreated: (acl: string) => Promise<void>;
}) {
  const t = useAccessT();
  const [acl, setAcl] = useState(initialAcl ?? "");
  const [kind, setKind] = useState<Kind>("user");
  const [subject, setSubject] = useState("");
  const [expires, setExpires] = useState("");
  const [except, setExcept] = useState<string[]>([]);
  const [err, setErr] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const needsSubject = kind !== "tenant";
  const exemptable = takesExceptGroups(kind);
  // A manager group may carry no binding (RFC HT D5): the server refuses it
  // with 409 group_is_manager_group, so the form says why before that.
  const managerGates = useMemo(() => new Map(groups.map((g) => [g.name, g.manager_of_gates ?? []])), [groups]);
  const subjectGates = kind === "group" ? (managerGates.get(subject.trim()) ?? []) : [];
  // The bound group itself is no exemption from its own binding.
  const exemptChoices = groups.filter((g) => !(kind === "group" && g.name === subject.trim()));
  const chosen = exemptable ? except.filter((g) => exemptChoices.some((c) => c.name === g)) : [];
  const ready = !!acl.trim() && (!needsSubject || !!subject.trim()) && subjectGates.length === 0;
  const toggleExcept = (name: string, on: boolean) =>
    setExcept((cur) => (on ? (cur.includes(name) ? cur : [...cur, name]) : cur.filter((g) => g !== name)));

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
          except_groups: chosen.length ? chosen : undefined,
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
      <DetailHeader crumbs={[{ label: t("access.acl.bindings.title"), onClick: onCancel }, { label: t("access.acl.bindings.newCrumb") }]} />
      <form className="console-detail-body users-form" onSubmit={submit}>
        <label>
          <span>{t("access.acl.bindings.ruleList")}</span>
          <input
            type="text"
            aria-label={t("access.acl.bindings.ruleList")}
            list="acl-list-names"
            placeholder={t("access.acl.bindings.ruleList")}
            value={acl}
            onChange={(e) => setAcl(e.target.value)}
            autoFocus={!initialAcl}
          />
          <datalist id="acl-list-names">
            {lists.map((l) => (
              <option key={l} value={l} />
            ))}
          </datalist>
        </label>
        <label>
          <span>{t("access.acl.bindings.bindTo")}</span>
          <select aria-label={t("access.acl.bindings.subjectKind")} value={kind} onChange={(e) => setKind(e.target.value as Kind)}>
            {KINDS.map((k) => (
              <option key={k} value={k}>
                {k === "tenant" ? t("access.acl.bindings.theWholeTenant") : kindLabel(t, k)}
              </option>
            ))}
          </select>
        </label>
        {needsSubject && (
          <label>
            <span>
              {kind === "user"
                ? t("access.acl.bindings.subjectLabel")
                : kind === "group"
                  ? t("access.acl.bindings.groupName")
                  : t("access.acl.bindings.tokenDefId")}
            </span>
            <input
              type="text"
              aria-label={t("access.acl.bindings.subjectId")}
              list={kind === "group" ? "acl-binding-groups" : undefined}
              value={subject}
              onChange={(e) => setSubject(e.target.value)}
              autoFocus={!!initialAcl}
            />
            <datalist id="acl-binding-groups">
              {groups
                .filter((g) => !g.manager_of_gates?.length)
                .map((g) => (
                  <option key={g.name} value={g.name} />
                ))}
            </datalist>
          </label>
        )}
        {subjectGates.length > 0 && (
          <p className="settings-help" role="status">
            {t("access.acl.bindings.managerGroupHint", { group: subject.trim(), gates: subjectGates.join(", ") })}
          </p>
        )}
        {exemptable && (
          <fieldset className="acl-except">
            <legend>{t("access.acl.bindings.exceptGroups")}</legend>
            <span className="settings-muted">{t("access.acl.bindings.exceptHelp", { max: MAX_EXCEPT_GROUPS })}</span>
            {exemptChoices.length === 0 && <span className="settings-muted">{t("access.acl.bindings.exceptNoGroups")}</span>}
            {exemptChoices.map((g) => {
              const on = chosen.includes(g.name);
              return (
                <label key={g.name}>
                  <input
                    type="checkbox"
                    checked={on}
                    disabled={!on && chosen.length >= MAX_EXCEPT_GROUPS}
                    onChange={(e) => toggleExcept(g.name, e.target.checked)}
                  />
                  <code>{g.name}</code>
                </label>
              );
            })}
          </fieldset>
        )}
        <label>
          <span>{t("access.acl.bindings.expiresOptional")}</span>
          <input type="datetime-local" aria-label={t("access.acl.bindings.expiresAt")} value={expires} onChange={(e) => setExpires(e.target.value)} />
        </label>
        <ErrorNotice error={err} />
        <div className="users-form-buttons">
          <button type="submit" className="console-btn console-primary" disabled={busy || !ready}>
            {busy ? "…" : t("access.acl.bindings.bind")}
          </button>
          <button type="button" className="console-btn" onClick={onCancel} disabled={busy}>
            {t("access.acl.common.cancel")}
          </button>
        </div>
      </form>
    </div>
  );
}

// ConfigPill marks an entry the config declares: listed, never written here.
export function ConfigPill({ what }: { what: "list" | "group" | "binding" }) {
  const t = useAccessT();
  const title =
    what === "list"
      ? t("access.acl.common.configPill.list")
      : what === "group"
        ? t("access.acl.common.configPill.group")
        : t("access.acl.common.configPill.binding");
  return (
    <span className="status-pill acl-pill-builtin" title={title}>
      {t("access.acl.common.configPill")}
    </span>
  );
}
