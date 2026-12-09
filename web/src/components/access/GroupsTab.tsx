import { useCallback, useEffect, useMemo, useState, type FormEvent } from "react";
import { X } from "lucide-react";
import { addGroupMember, deleteGroup, getGroup, listGroups, removeGroupMember, upsertGroup, type GroupRow } from "../../api";
import { effectiveMembers, membershipTree, type MembersIndex, type TreeNode } from "../../lib/aclAccess";
import ErrorNotice from "../ErrorNotice";
import { AccessTitle } from "./AccessConsole";
import { ConfigPill } from "./BindingsTab";
import { useFocusTenant, usePrincipal } from "../Layout";
import Splitter from "../Splitter";
import { CollapseButton, DetailHeader, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../console/parts";
import { useAccessT, type AccessT } from "../../i18n/access";
import { kindLabel } from "./labels";

// GroupsTab — the tenant's user groups (/access/groups), as the two-pane console
// of the other pages: the groups on the left in sections by where they come from
// (stored here, synced from an identity provider, declared in the config), the
// selected group on the right with Delete in its header, its direct members (users
// and nested groups, with add / remove), the nesting tree and the effective
// (transitive) users. The server returns direct members only, so the closure is
// computed here from every group's members (one GET per group; a tenant's group
// count is small, and the list is what the operator is looking at anyway).
// GET /v1/_groups/{name}/effective answers the same question server-side, but
// without the chain each user comes through, and the tree and the Users page need
// every group's members anyway.
//
// A group the config declares has no stored row to fetch: its members come with
// the list entry. An IdP-synced group's members are managed at the provider (the
// server refuses member writes, 409 group_external). Both are read-only here.

export async function loadMembersIndex(groups: GroupRow[], tenant?: string): Promise<MembersIndex> {
  const stored = groups.filter((g) => g.source !== "config");
  const details = await Promise.all(stored.map((g) => getGroup(g.name, tenant)));
  const idx: MembersIndex = {};
  details.forEach((d, i) => {
    idx[stored[i].name] = d.members ?? [];
  });
  for (const g of groups) {
    if (g.source !== "config") continue;
    idx[g.name] = [
      ...(g.members ?? []).map((id) => ({ group: g.name, member_kind: "user" as const, member_id: id, added_at: "" })),
      ...(g.groups ?? []).map((id) => ({ group: g.name, member_kind: "group" as const, member_id: id, added_at: "" })),
    ];
  }
  return idx;
}

export type GroupSection = "stored" | "external" | "config";

export const GROUP_SECTIONS: { id: GroupSection; label: string; about: string }[] = [
  { id: "stored", label: "groups", about: "Groups kept here: add and remove members, or delete the group." },
  {
    id: "external",
    label: "from identity providers",
    about: "Synced from an identity provider at sign-in; its members are managed at the provider and read-only here.",
  },
  { id: "config", label: "from config", about: "Declared in the server's config (groups:); change them there. Read-only here." },
];

// The sections' words in the page's language; GROUP_SECTIONS keeps the English.
export function groupSectionText(t: AccessT, id: GroupSection): { label: string; about: string } {
  switch (id) {
    case "stored":
      return { label: t("access.acl.groups.section.stored"), about: t("access.acl.groups.section.stored.about") };
    case "external":
      return { label: t("access.acl.groups.section.external"), about: t("access.acl.groups.section.external.about") };
    case "config":
      return { label: t("access.acl.groups.section.config"), about: t("access.acl.groups.section.config.about") };
  }
}

export function groupSection(g: GroupRow): GroupSection {
  if (g.source === "config") return "config";
  if (g.external_id) return "external";
  return "stored";
}

// memberCounts is a group's direct users and nested groups, and its effective
// (transitive) users.
export function memberCounts(name: string, idx: MembersIndex): { users: number; groups: number; effective: number } {
  const members = idx[name] ?? [];
  return {
    users: members.filter((m) => m.member_kind === "user").length,
    groups: members.filter((m) => m.member_kind === "group").length,
    effective: effectiveMembers(name, idx).length,
  };
}

type Selection = { kind: "group"; name: string } | { kind: "section"; id: GroupSection } | { kind: "new" } | null;

export default function GroupsTab() {
  const t = useAccessT();
  const principal = usePrincipal();
  const focusTenant = useFocusTenant();
  // Admin's ?tenant= focus; a tenant operator is confined server-side and the
  // parameter is ignored for it.
  const tenant = principal?.is_admin && focusTenant ? focusTenant : undefined;
  // Without a focus the server acts in the caller's own tenant; open mode has no
  // principal, so that is the shared "" tenant.
  const tenantLabel = tenant ?? (principal?.open_mode ? "" : principal?.tenant_id ?? "");

  const [groups, setGroups] = useState<GroupRow[] | null>(null);
  const [idx, setIdx] = useState<MembersIndex>({});
  const [err, setErr] = useState<unknown>(null);
  const [loading, setLoading] = useState(false);
  const [filter, setFilter] = useState("");
  const [closed, setClosed] = useState<ReadonlySet<GroupSection>>(new Set());
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.groups.collapsed.tree");
  const [selection, setSelection] = useState<Selection>(null);

  const refresh = useCallback(async () => {
    setErr(null);
    setLoading(true);
    try {
      const r = await listGroups(tenant);
      const gs = r.groups ?? [];
      setGroups(gs);
      setIdx(await loadMembersIndex(gs, tenant));
    } catch (e) {
      setErr(e);
      setGroups((g) => g ?? []);
    } finally {
      setLoading(false);
    }
  }, [tenant]);

  useEffect(() => {
    void refresh();
  }, [refresh]);

  const q = filter.trim().toLowerCase();
  const filtering = q !== "";
  const bySection = useMemo(() => {
    const out: Record<GroupSection, GroupRow[]> = { stored: [], external: [], config: [] };
    for (const g of groups ?? []) {
      if (filtering && !g.name.toLowerCase().includes(q) && !(g.description ?? "").toLowerCase().includes(q)) continue;
      out[groupSection(g)].push(g);
    }
    for (const k of Object.keys(out) as GroupSection[]) out[k].sort((a, b) => a.name.localeCompare(b.name));
    return out;
  }, [groups, q, filtering]);

  // Open on the first group.
  useEffect(() => {
    if (selection || !groups || groups.length === 0) return;
    const first = GROUP_SECTIONS.flatMap((s) => bySection[s.id])[0];
    if (first) setSelection({ kind: "group", name: first.name });
  }, [groups, bySection, selection]);

  const managerOf = useMemo(
    () => Object.fromEntries((groups ?? []).filter((g) => g.manager_of_gates?.length).map((g) => [g.name, g.manager_of_gates!])),
    [groups],
  );

  const selectedGroup = selection?.kind === "group" ? (groups ?? []).find((g) => g.name === selection.name) : undefined;

  const toggle = (id: GroupSection) =>
    setClosed((cur) => {
      const n = new Set(cur);
      if (n.has(id)) n.delete(id);
      else n.add(id);
      return n;
    });

  const remove = async (name: string) => {
    if (!confirm(t("access.acl.groups.confirmDelete", { name }))) return;
    try {
      await deleteGroup(name, tenant);
      setSelection(null);
      await refresh();
    } catch (e) {
      setErr(e);
    }
  };

  const tree = (
    <div className="console-pane">
      <div className="console-toolbar">
        <span className="console-tree-count">
          {t("access.acl.groups.count", { count: (groups ?? []).length })}
        </span>
        <div className="console-toolbar-actions">
          <button
            type="button"
            className="console-btn console-icon-btn"
            onClick={() => void refresh()}
            disabled={loading}
            title={t("access.acl.groups.reload")}
            aria-label={t("access.acl.groups.reload")}
          >
            ↻
          </button>
          <button
            type="button"
            className="console-btn console-primary"
            onClick={() => setSelection({ kind: "new" })}
            title={t("access.acl.groups.newTitle")}
          >
            {t("access.acl.common.new")}
          </button>
          <CollapseButton label={t("access.acl.groups.pane")} onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-find" role="search">
        <input
          type="search"
          placeholder={t("access.acl.common.filterNameDesc")}
          aria-label={t("access.acl.groups.filterAria")}
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
        />
      </div>
      <div className="console-tree-box">
        <ul className="etree" role="tree" aria-label={t("access.acl.groups.treeAria")} onKeyDown={treeKeyDown}>
          {GROUP_SECTIONS.map((sec) => {
            const rows = bySection[sec.id];
            const text = groupSectionText(t, sec.id);
            if (rows.length === 0) return null;
            const sectionSelected = selection?.kind === "section" && selection.id === sec.id;
            return (
              <TreeItem
                key={sec.id}
                depth={0}
                className="onto-section"
                expandable
                expanded={filtering || !closed.has(sec.id)}
                onToggle={() => toggle(sec.id)}
                selected={sectionSelected}
                onSelect={() => setSelection({ kind: "section", id: sec.id })}
                tabbable={sectionSelected}
                name={text.label}
                title={text.about}
                count={
                  <span className="etree-count" aria-label={t("access.acl.groups.countGroups", { count: rows.length })}>
                    {rows.length}
                  </span>
                }
              >
                {rows.map((g) => {
                  const c = memberCounts(g.name, idx);
                  return (
                    <TreeItem
                      key={g.name}
                      depth={1}
                      expandable={false}
                      expanded={false}
                      onToggle={() => {}}
                      selected={selectedGroup?.name === g.name}
                      onSelect={() => setSelection({ kind: "group", name: g.name })}
                      tabbable={selectedGroup?.name === g.name}
                      name={g.name}
                      title={[g.name, g.description, t("access.acl.groups.rowTitle", { users: c.users, groups: c.groups, effective: c.effective })]
                        .filter(Boolean)
                        .join(" — ")}
                      marks={
                        c.groups > 0 || g.manager_of_gates?.length ? (
                          <span className="etree-marks">
                            {g.manager_of_gates?.length ? (
                              <span className="console-mark">{t("access.acl.groups.managerMark")}</span>
                            ) : null}
                            {c.groups > 0 && (
                              <span className="console-mark">
                                {t("access.acl.groups.nested", { count: c.groups })}
                              </span>
                            )}
                          </span>
                        ) : undefined
                      }
                      count={
                        <span className="etree-count" aria-label={t("access.acl.groups.countEffective", { count: c.effective })}>
                          {c.effective}
                        </span>
                      }
                    />
                  );
                })}
              </TreeItem>
            );
          })}
        </ul>
        {groups && groups.length === 0 && <p className="console-tree-note">{t("access.acl.groups.empty")}</p>}
        {filtering && GROUP_SECTIONS.every((s) => bySection[s.id].length === 0) && (groups ?? []).length > 0 && (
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
      <NewGroup
        tenant={tenant}
        onCancel={() => setSelection(null)}
        onCreated={async (name) => {
          await refresh();
          setSelection({ kind: "group", name });
        }}
      />
    );
  } else if (selectedGroup) {
    detail = (
      <GroupDetail
        key={selectedGroup.name}
        group={selectedGroup}
        idx={idx}
        allGroups={(groups ?? []).map((g) => g.name)}
        managerOf={managerOf}
        tenant={tenant}
        onSelectSection={() => setSelection({ kind: "section", id: groupSection(selectedGroup) })}
        onChanged={refresh}
        onDelete={() => void remove(selectedGroup.name)}
      />
    );
  } else {
    const sec = selection?.kind === "section" ? groupSectionText(t, selection.id) : undefined;
    const pageTitle = t("access.acl.groups.title");
    detail = (
      <div className="console-detail">
        <DetailHeader
          crumbs={sec ? [{ label: pageTitle, onClick: () => setSelection(null) }, { label: sec.label }] : [{ label: pageTitle }]}
          actions={
            <button type="button" className="console-primary" onClick={() => setSelection({ kind: "new" })}>
              {t("access.acl.groups.newGroup")}
            </button>
          }
        />
        <div className="console-detail-body">
          {sec && <p className="settings-help">{sec.about}</p>}
          <p className="settings-help">{t("access.acl.groups.help")}</p>
        </div>
      </div>
    );
  }

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>{t("access.acl.groups.title")}</h2>
        <AccessTitle mode={principal?.acl_mode} tenantLabel={tenantLabel} />
      </div>
      <ErrorNotice error={err} />
      <Splitter
        className="console-split"
        defaultLeftWidth={300}
        minLeftWidth={220}
        minRightWidth={420}
        storageKey="loomcycle.split.groups"
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={<PaneRail label={t("access.acl.groups.pane")} onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">{detail}</div>
      </Splitter>
    </div>
  );
}

function NewGroup({
  tenant,
  onCancel,
  onCreated,
}: {
  tenant?: string;
  onCancel: () => void;
  onCreated: (name: string) => Promise<void>;
}) {
  const t = useAccessT();
  const [name, setName] = useState("");
  const [description, setDescription] = useState("");
  const [err, setErr] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const n = name.trim();
    if (busy || !n) return;
    setBusy(true);
    setErr(null);
    try {
      await upsertGroup({ name: n, description: description.trim() || undefined }, tenant);
      await onCreated(n);
    } catch (e2) {
      setErr(e2);
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: t("access.acl.groups.title"), onClick: onCancel }, { label: t("access.acl.groups.newCrumb") }]} />
      <form className="console-detail-body users-form" onSubmit={submit}>
        <label>
          <span>{t("access.acl.groups.name")}</span>
          <input
            type="text"
            placeholder={t("access.acl.groups.namePlaceholder")}
            value={name}
            onChange={(e) => setName(e.target.value)}
            autoFocus
          />
        </label>
        <label>
          <span>{t("access.acl.common.descOptional")}</span>
          <input type="text" value={description} onChange={(e) => setDescription(e.target.value)} />
        </label>
        <ErrorNotice error={err} />
        <div className="users-form-buttons">
          <button type="submit" className="console-btn console-primary" disabled={busy || !name.trim()}>
            {busy ? "…" : t("access.acl.common.create")}
          </button>
          <button type="button" className="console-btn" onClick={onCancel} disabled={busy}>
            {t("access.acl.common.cancel")}
          </button>
        </div>
      </form>
    </div>
  );
}

export function GroupDetail({
  group,
  idx,
  allGroups,
  managerOf = {},
  tenant,
  onSelectSection,
  onChanged,
  onDelete,
}: {
  group: GroupRow;
  idx: MembersIndex;
  allGroups: string[];
  // Group name -> the gates that list it in manager_groups (RFC HT D4).
  managerOf?: Readonly<Record<string, string[]>>;
  tenant?: string;
  onSelectSection: () => void;
  onChanged: () => Promise<void>;
  onDelete: () => void;
}) {
  const t = useAccessT();
  const [kind, setKind] = useState<"user" | "group">("user");
  const [id, setId] = useState("");
  const [err, setErr] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const members = idx[group.name] ?? [];
  const section = { id: groupSection(group), ...groupSectionText(t, groupSection(group)) };
  const external = section.id === "external";
  const config = section.id === "config";
  const readOnly = external || config;
  const c = memberCounts(group.name, idx);
  // A manager group may not hold groups nor be nested (RFC HT D5): the server
  // refuses either edge with 409 group_is_manager_group, so the form offers
  // neither and says why.
  const managerGates = group.manager_of_gates ?? [];
  const memberKind = managerGates.length > 0 ? "user" : kind;
  const nestedGates = memberKind === "group" ? (managerOf[id.trim()] ?? []) : [];

  const add = async (e: FormEvent) => {
    e.preventDefault();
    if (busy || !id.trim() || nestedGates.length > 0) return;
    setBusy(true);
    setErr(null);
    try {
      await addGroupMember(group.name, memberKind, id.trim(), tenant);
      setId("");
      await onChanged();
    } catch (e2) {
      setErr(e2);
    } finally {
      setBusy(false);
    }
  };
  const drop = async (k: string, mid: string) => {
    setErr(null);
    try {
      await removeGroupMember(group.name, k, mid, tenant);
      await onChanged();
    } catch (e2) {
      setErr(e2);
    }
  };

  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[{ label: section.label, onClick: onSelectSection }, { label: group.name }]}
        actions={
          !config && (
            <button type="button" className="danger" onClick={onDelete} title={t("access.acl.groups.deleteTitle")}>
              {t("access.acl.common.delete")}
            </button>
          )
        }
      />
      <div className="console-detail-body">
        {group.description && <p className="channel-description">{group.description}</p>}
        {readOnly && (
          <p className="settings-help">
            {config && <ConfigPill what="group" />}{" "}
            {external ? t("access.acl.groups.externalNote") : t("access.acl.groups.configNote")}
          </p>
        )}
        {managerGates.length > 0 && (
          <p className="settings-help">{t("access.acl.groups.managerNote", { gates: managerGates.join(", ") })}</p>
        )}
        <MetaGrid
          rows={[
            [
              t("access.acl.groups.directMembers"),
              `${t("access.acl.groups.users", { count: c.users })}, ${t("access.acl.groups.groups", { count: c.groups })}`,
            ],
            [t("access.acl.groups.effectiveUsers"), String(c.effective)],
            [t("access.acl.groups.externalId"), group.external_id ? <code key="x">{group.external_id}</code> : null],
            [t("access.acl.groups.managerOf"), managerGates.length ? <code key="m">{managerGates.join(", ")}</code> : null],
            [t("access.acl.groups.created"), group.created_at ? <time dateTime={group.created_at}>{group.created_at}</time> : null],
            [t("access.acl.groups.createdBy"), group.created_by ?? null],
          ]}
        />

        <div className="console-section-label">{t("access.acl.groups.directMembers")}</div>
        {members.length === 0 && <div className="settings-muted">{t("access.acl.groups.noMembers")}</div>}
        <ul className="acl-members">
          {members.map((m) => (
            <li key={m.member_kind + ":" + m.member_id}>
              <span className={"acl-kind acl-kind-" + m.member_kind}>{kindLabel(t, m.member_kind)}</span> <code>{m.member_id}</code>
              {!readOnly && (
                <button
                  type="button"
                  className="ghost-btn acl-inline-btn"
                  title={t("access.acl.groups.removeMember")}
                  aria-label={t("access.acl.groups.removeMemberAria", { kind: kindLabel(t, m.member_kind), id: m.member_id })}
                  onClick={() => void drop(m.member_kind, m.member_id)}
                >
                  <X size={12} />
                </button>
              )}
            </li>
          ))}
        </ul>
        {!readOnly && (
          <form className="acl-form-row" onSubmit={add}>
            <select aria-label={t("access.acl.groups.memberKind")} value={memberKind} onChange={(e) => setKind(e.target.value as "user" | "group")}>
              <option value="user">{kindLabel(t, "user")}</option>
              {managerGates.length === 0 && <option value="group">{kindLabel(t, "group")}</option>}
            </select>
            <input
              type="text"
              aria-label={t("access.acl.groups.memberId")}
              list={memberKind === "group" ? "acl-group-names" : undefined}
              placeholder={memberKind === "user" ? t("access.acl.groups.subject") : t("access.acl.groups.groupName")}
              value={id}
              onChange={(e) => setId(e.target.value)}
            />
            <datalist id="acl-group-names">
              {allGroups
                .filter((g) => g !== group.name && !managerOf[g])
                .map((g) => (
                  <option key={g} value={g} />
                ))}
            </datalist>
            <button type="submit" className="console-btn" disabled={busy || !id.trim() || nestedGates.length > 0}>
              {t("access.acl.common.add")}
            </button>
          </form>
        )}
        {!readOnly && nestedGates.length > 0 && (
          <p className="settings-help" role="status">
            {t("access.acl.groups.managerNoNest", { group: id.trim(), gates: nestedGates.join(", ") })}
          </p>
        )}
        <ErrorNotice error={err} />

        {c.groups > 0 && (
          <>
            <div className="console-section-label">{t("access.acl.groups.nesting")}</div>
            <MembershipTree node={membershipTree(group.name, idx)} />
          </>
        )}
        <div className="console-section-label">{t("access.acl.groups.effectiveUsers")}</div>
        <EffectiveMembers group={group.name} idx={idx} />
      </div>
    </div>
  );
}

export function MembershipTree({ node }: { node: TreeNode }) {
  const t = useAccessT();
  return (
    <ul className="acl-tree">
      <li>
        <span className="acl-kind acl-kind-group">{kindLabel(t, "group")}</span> <code>{node.name}</code>
        {node.cycle && <span className="settings-muted">{" "}{t("access.acl.groups.cycle")}</span>}
        {node.truncated && <span className="settings-muted">{" "}{t("access.acl.groups.truncated")}</span>}
        {(node.users.length > 0 || node.groups.length > 0) && (
          <ul>
            {node.users.map((u) => (
              <li key={"u:" + u}>
                <span className="acl-kind acl-kind-user">{kindLabel(t, "user")}</span> <code>{u}</code>
              </li>
            ))}
            {node.groups.map((g, i) => (
              <li key={"g:" + g.name + i} className="acl-tree-nested">
                <MembershipTree node={g} />
              </li>
            ))}
          </ul>
        )}
      </li>
    </ul>
  );
}

export function EffectiveMembers({ group, idx }: { group: string; idx: MembersIndex }) {
  const t = useAccessT();
  const eff = effectiveMembers(group, idx);
  if (eff.length === 0) return <div className="settings-muted">{t("access.acl.groups.noEffective")}</div>;
  return (
    <ul className="acl-members">
      {eff.map((m) => (
        <li key={m.subject}>
          <code>{m.subject}</code>
          <span className="settings-muted">
            {" — "}
            {m.via.length === 0 ? t("access.acl.groups.effDirect") : t("access.acl.groups.effVia", { chain: m.via.join(" → ") })}
          </span>
        </li>
      ))}
    </ul>
  );
}
