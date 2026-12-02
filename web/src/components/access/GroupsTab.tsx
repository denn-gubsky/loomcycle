import { useCallback, useEffect, useMemo, useState, type FormEvent } from "react";
import { X } from "lucide-react";
import { addGroupMember, deleteGroup, getGroup, listGroups, removeGroupMember, upsertGroup, type GroupRow } from "../../api";
import { aclModeText, effectiveMembers, membershipTree, type MembersIndex, type TreeNode } from "../../lib/aclAccess";
import ErrorNotice from "../ErrorNotice";
import { ConfigPill } from "./BindingsTab";
import { useFocusTenant, usePrincipal } from "../Layout";
import Splitter from "../Splitter";
import { CollapseButton, DetailHeader, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../console/parts";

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
  const principal = usePrincipal();
  const focusTenant = useFocusTenant();
  // Admin's ?tenant= focus; a tenant operator is confined server-side and the
  // parameter is ignored for it.
  const tenant = principal?.is_admin && focusTenant ? focusTenant : undefined;
  // Without a focus the server acts in the caller's own tenant; open mode has no
  // principal, so that is the shared "" tenant.
  const tenantLabel = tenant ?? (principal?.open_mode ? "" : principal?.tenant_id ?? "");
  const mode = aclModeText(principal?.acl_mode);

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

  const selectedGroup = selection?.kind === "group" ? (groups ?? []).find((g) => g.name === selection.name) : undefined;

  const toggle = (id: GroupSection) =>
    setClosed((cur) => {
      const n = new Set(cur);
      if (n.has(id)) n.delete(id);
      else n.add(id);
      return n;
    });

  const remove = async (name: string) => {
    if (!confirm(`Delete group "${name}"? Its memberships go with it; bindings to it stay and apply to no one.`)) return;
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
          {(groups ?? []).length} group{(groups ?? []).length === 1 ? "" : "s"}
        </span>
        <div className="console-toolbar-actions">
          <button
            type="button"
            className="console-btn console-icon-btn"
            onClick={() => void refresh()}
            disabled={loading}
            title="Reload the groups"
            aria-label="Reload the groups"
          >
            ↻
          </button>
          <button
            type="button"
            className="console-btn console-primary"
            onClick={() => setSelection({ kind: "new" })}
            title="Create a group"
          >
            + New
          </button>
          <CollapseButton label="group list" onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-find" role="search">
        <input
          type="search"
          placeholder="filter by name or description…"
          aria-label="Filter groups by name or description"
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
        />
      </div>
      <div className="console-tree-box">
        <ul className="etree" role="tree" aria-label="Groups" onKeyDown={treeKeyDown}>
          {GROUP_SECTIONS.map((sec) => {
            const rows = bySection[sec.id];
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
                name={sec.label}
                title={sec.about}
                count={
                  <span className="etree-count" aria-label={`${rows.length} groups`}>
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
                      title={[g.name, g.description, `${c.users} users, ${c.groups} groups direct; ${c.effective} effective users`]
                        .filter(Boolean)
                        .join(" — ")}
                      marks={
                        c.groups > 0 ? (
                          <span className="etree-marks">
                            <span className="console-mark">
                              {c.groups} nested
                            </span>
                          </span>
                        ) : undefined
                      }
                      count={
                        <span className="etree-count" aria-label={`${c.effective} effective users`}>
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
        {groups && groups.length === 0 && <p className="console-tree-note">no groups yet</p>}
        {filtering && GROUP_SECTIONS.every((s) => bySection[s.id].length === 0) && (groups ?? []).length > 0 && (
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
        tenant={tenant}
        onSelectSection={() => setSelection({ kind: "section", id: groupSection(selectedGroup) })}
        onChanged={refresh}
        onDelete={() => void remove(selectedGroup.name)}
      />
    );
  } else {
    const sec = selection?.kind === "section" ? GROUP_SECTIONS.find((s) => s.id === selection.id) : undefined;
    detail = (
      <div className="console-detail">
        <DetailHeader
          crumbs={sec ? [{ label: "Groups", onClick: () => setSelection(null) }, { label: sec.label }] : [{ label: "Groups" }]}
          actions={
            <button type="button" className="console-primary" onClick={() => setSelection({ kind: "new" })}>
              + New group
            </button>
          }
        />
        <div className="console-detail-body">
          {sec && <p className="settings-help">{sec.about}</p>}
          <p className="settings-help">
            Groups of users, which rule lists can be bound to. A group may hold other groups; a user in a nested
            group is in every group above it.
          </p>
        </div>
      </div>
    );
  }

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>Groups</h2>
        <span className="settings-muted" title={mode.sentence}>
          tenant <code>{tenantLabel || "(shared)"}</code> · mode <code>{mode.label}</code>
        </span>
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
        leftRail={<PaneRail label="group list" onExpand={() => setTreeHidden(false)} />}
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
      <DetailHeader crumbs={[{ label: "Groups", onClick: onCancel }, { label: "new group" }]} />
      <form className="console-detail-body users-form" onSubmit={submit}>
        <label>
          <span>name</span>
          <input type="text" placeholder="e.g. support" value={name} onChange={(e) => setName(e.target.value)} autoFocus />
        </label>
        <label>
          <span>description (optional)</span>
          <input type="text" value={description} onChange={(e) => setDescription(e.target.value)} />
        </label>
        <ErrorNotice error={err} />
        <div className="users-form-buttons">
          <button type="submit" className="console-btn console-primary" disabled={busy || !name.trim()}>
            {busy ? "…" : "Create"}
          </button>
          <button type="button" className="console-btn" onClick={onCancel} disabled={busy}>
            Cancel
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
  tenant,
  onSelectSection,
  onChanged,
  onDelete,
}: {
  group: GroupRow;
  idx: MembersIndex;
  allGroups: string[];
  tenant?: string;
  onSelectSection: () => void;
  onChanged: () => Promise<void>;
  onDelete: () => void;
}) {
  const [kind, setKind] = useState<"user" | "group">("user");
  const [id, setId] = useState("");
  const [err, setErr] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const members = idx[group.name] ?? [];
  const section = GROUP_SECTIONS.find((s) => s.id === groupSection(group))!;
  const external = section.id === "external";
  const config = section.id === "config";
  const readOnly = external || config;
  const c = memberCounts(group.name, idx);

  const add = async (e: FormEvent) => {
    e.preventDefault();
    if (busy || !id.trim()) return;
    setBusy(true);
    setErr(null);
    try {
      await addGroupMember(group.name, kind, id.trim(), tenant);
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
            <button type="button" className="danger" onClick={onDelete} title="Delete the group and its memberships">
              Delete
            </button>
          )
        }
      />
      <div className="console-detail-body">
        {group.description && <p className="channel-description">{group.description}</p>}
        {readOnly && (
          <p className="settings-help">
            {config && <ConfigPill what="group" />}{" "}
            {external
              ? "Managed by an identity provider: its members are read-only here."
              : "Declared in the config: change it there."}
          </p>
        )}
        <MetaGrid
          rows={[
            ["direct members", `${c.users} user${c.users === 1 ? "" : "s"}, ${c.groups} group${c.groups === 1 ? "" : "s"}`],
            ["effective users", String(c.effective)],
            ["external id", group.external_id ? <code key="x">{group.external_id}</code> : null],
            ["created", group.created_at ? <time dateTime={group.created_at}>{group.created_at}</time> : null],
            ["created by", group.created_by ?? null],
          ]}
        />

        <div className="console-section-label">direct members</div>
        {members.length === 0 && <div className="settings-muted">no members yet.</div>}
        <ul className="acl-members">
          {members.map((m) => (
            <li key={m.member_kind + ":" + m.member_id}>
              <span className={"acl-kind acl-kind-" + m.member_kind}>{m.member_kind}</span> <code>{m.member_id}</code>
              {!readOnly && (
                <button
                  type="button"
                  className="ghost-btn acl-inline-btn"
                  title="Remove member"
                  aria-label={`Remove ${m.member_kind} ${m.member_id}`}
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
            <select aria-label="member kind" value={kind} onChange={(e) => setKind(e.target.value as "user" | "group")}>
              <option value="user">user</option>
              <option value="group">group</option>
            </select>
            <input
              type="text"
              aria-label="member id"
              list={kind === "group" ? "acl-group-names" : undefined}
              placeholder={kind === "user" ? "subject" : "group name"}
              value={id}
              onChange={(e) => setId(e.target.value)}
            />
            <datalist id="acl-group-names">
              {allGroups
                .filter((g) => g !== group.name)
                .map((g) => (
                  <option key={g} value={g} />
                ))}
            </datalist>
            <button type="submit" className="console-btn" disabled={busy || !id.trim()}>
              Add
            </button>
          </form>
        )}
        <ErrorNotice error={err} />

        {c.groups > 0 && (
          <>
            <div className="console-section-label">nesting</div>
            <MembershipTree node={membershipTree(group.name, idx)} />
          </>
        )}
        <div className="console-section-label">effective users</div>
        <EffectiveMembers group={group.name} idx={idx} />
      </div>
    </div>
  );
}

export function MembershipTree({ node }: { node: TreeNode }) {
  return (
    <ul className="acl-tree">
      <li>
        <span className="acl-kind acl-kind-group">group</span> <code>{node.name}</code>
        {node.cycle && <span className="settings-muted"> (already above — a cycle)</span>}
        {node.truncated && <span className="settings-muted"> (deeper than the nesting cap)</span>}
        {(node.users.length > 0 || node.groups.length > 0) && (
          <ul>
            {node.users.map((u) => (
              <li key={"u:" + u}>
                <span className="acl-kind acl-kind-user">user</span> <code>{u}</code>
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
  const eff = effectiveMembers(group, idx);
  if (eff.length === 0) return <div className="settings-muted">no users, directly or through nested groups.</div>;
  return (
    <ul className="acl-members">
      {eff.map((m) => (
        <li key={m.subject}>
          <code>{m.subject}</code>
          <span className="settings-muted">{m.via.length === 0 ? " — direct" : ` — via ${m.via.join(" → ")}`}</span>
        </li>
      ))}
    </ul>
  );
}
