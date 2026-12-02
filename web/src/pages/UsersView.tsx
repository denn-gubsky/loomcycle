import { useCallback, useEffect, useMemo, useState, type FormEvent } from "react";
import { createUser, deleteUser, listUsers, updateUser, type UpdateUserBody, type UserSummary } from "../api";
import { useFocusTenant } from "../components/Layout";
import Splitter from "../components/Splitter";
import UserAccessCell, { useAccessSnapshot, type AccessSnapshot } from "../components/UserAccessCell";
import { CollapseButton, DetailHeader, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../components/console/parts";
import { approveUser } from "../lib/identityLinks";
import { SECTIONS, activityLabel, groupUsers, sectionOf, type UserSection } from "./users/model";
import { UserTokensPanel } from "./users/tokens";

// UsersView — RFC BX P2c: the tenant-operator Users console, laid out as the
// two-pane console of the other pages: the users on the left in sections by
// status (pending first, so an approval is not missed), the selected one on the
// right with its actions in the header, its record, its groups and rule lists, and
// its bearer tokens (mint / revoke, delegated minting). Tenant-scoped by the API:
// a substrate:tenant operator manages only its own tenant's users; an admin sees
// all rows and focuses one tenant via the topbar switcher. The page is data-driven
// — no client-side role branch (the server scopes and gates each op).
//
// A minted token's plaintext is shown ONCE in a reveal box; scopes are DERIVED
// server-side from the user's access_mode (the console never sends scopes), so a
// tenant-mode member gets runs + channels and an isolated member gets
// substrate:user only.

const ACCESS_MODES = ["tenant", "isolated"] as const;
const STATUSES = ["active", "disabled"] as const;

type Selection = { kind: "user"; id: string } | { kind: "section"; id: UserSection } | { kind: "new" } | null;

export default function UsersView() {
  const focusTenant = useFocusTenant();
  const tenant = focusTenant || undefined;
  const [users, setUsers] = useState<UserSummary[] | null>(null);
  const [err, setErr] = useState("");
  const [loading, setLoading] = useState(false);
  // Groups and bindings for the access section; re-read on every refresh.
  const [accessKey, setAccessKey] = useState(0);
  const access = useAccessSnapshot(tenant, accessKey);
  const [filter, setFilter] = useState("");
  const [closed, setClosed] = useState<ReadonlySet<UserSection>>(new Set());
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.users.collapsed.tree");
  const [selection, setSelection] = useState<Selection>(null);

  const fetchUsers = useCallback(async () => {
    setLoading(true);
    setErr("");
    setAccessKey((k) => k + 1);
    try {
      const resp = await listUsers(tenant);
      setUsers(resp.users ?? []);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setLoading(false);
    }
  }, [tenant]);

  useEffect(() => {
    void fetchUsers();
  }, [fetchUsers]);

  const groups = useMemo(() => groupUsers(users ?? [], filter), [users, filter]);
  const filtering = filter.trim() !== "";

  // Open on the first pending user (an approval waits on it), else the first user.
  useEffect(() => {
    if (selection || !users || users.length === 0) return;
    const first = SECTIONS.flatMap((s) => groups[s.id])[0];
    if (first) setSelection({ kind: "user", id: first.user_id });
  }, [users, groups, selection]);

  const selectedUser =
    selection?.kind === "user" ? (users ?? []).find((u) => u.user_id === selection.id) : undefined;

  const toggle = (id: UserSection) =>
    setClosed((cur) => {
      const n = new Set(cur);
      if (n.has(id)) n.delete(id);
      else n.add(id);
      return n;
    });

  const tree = (
    <div className="console-pane">
      <div className="console-toolbar">
        <span className="console-tree-count">
          {(users ?? []).length.toLocaleString("en-US")} user{(users ?? []).length === 1 ? "" : "s"}
        </span>
        <div className="console-toolbar-actions">
          <button
            type="button"
            className="console-btn console-icon-btn"
            onClick={() => void fetchUsers()}
            disabled={loading}
            title="Reload the users"
            aria-label="Reload the users"
          >
            ↻
          </button>
          <button
            type="button"
            className="console-btn console-primary"
            onClick={() => setSelection({ kind: "new" })}
            title="Register a new user"
          >
            + New
          </button>
          <CollapseButton label="user list" onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-find" role="search">
        <input
          type="search"
          placeholder="filter by subject or name…"
          aria-label="Filter users by subject or display name"
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
        />
      </div>
      <div className="console-tree-box">
        <ul className="etree" role="tree" aria-label="Users" onKeyDown={treeKeyDown}>
          {SECTIONS.map((sec) => {
            const rows = groups[sec.id];
            if (rows.length === 0) return null;
            const sectionSelected = selection?.kind === "section" && selection.id === sec.id;
            return (
              <TreeItem
                key={sec.id}
                depth={0}
                className={`onto-section${sec.id === "pending" ? " users-pending" : ""}`}
                expandable
                expanded={filtering || !closed.has(sec.id)}
                onToggle={() => toggle(sec.id)}
                selected={sectionSelected}
                onSelect={() => setSelection({ kind: "section", id: sec.id })}
                tabbable={sectionSelected}
                name={sec.label}
                title={sec.about}
                count={
                  <span className="etree-count" aria-label={`${rows.length} users`}>
                    {rows.length}
                  </span>
                }
              >
                {rows.map((u) => (
                  <TreeItem
                    key={u.user_id}
                    depth={1}
                    expandable={false}
                    expanded={false}
                    onToggle={() => {}}
                    selected={selectedUser?.user_id === u.user_id}
                    onSelect={() => setSelection({ kind: "user", id: u.user_id })}
                    tabbable={selectedUser?.user_id === u.user_id}
                    name={u.display_name || u.user_id}
                    title={[u.user_id, u.display_name, activityLabel(u)].filter(Boolean).join(" — ")}
                    marks={
                      <span className="etree-marks">
                        {u.display_name && <span className="console-mark users-subject">{u.user_id}</span>}
                        {u.access_mode === "isolated" && <span className="console-mark">isolated</span>}
                        {u.running_count > 0 && <span className="console-mark console-mark-warn">{u.running_count} running</span>}
                      </span>
                    }
                    count={
                      <span className="etree-count" aria-label={activityLabel(u)}>
                        {u.total_count.toLocaleString("en-US")}
                      </span>
                    }
                  />
                ))}
              </TreeItem>
            );
          })}
        </ul>
        {users && users.length === 0 && <p className="console-tree-note">no users yet</p>}
        {filtering && SECTIONS.every((s) => groups[s.id].length === 0) && (users ?? []).length > 0 && (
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
      <NewUser
        tenant={tenant}
        onCancel={() => setSelection(null)}
        onCreated={async (subject) => {
          await fetchUsers();
          setSelection({ kind: "user", id: subject });
        }}
      />
    );
  } else if (selectedUser) {
    detail = (
      <UserDetail
        key={selectedUser.user_id}
        user={selectedUser}
        tenant={tenant}
        access={access.snap}
        accessErr={access.err}
        onSelectSection={() => setSelection({ kind: "section", id: sectionOf(selectedUser) })}
        onChanged={fetchUsers}
        onDeleted={async () => {
          setSelection(null);
          await fetchUsers();
        }}
      />
    );
  } else {
    const sec = selection?.kind === "section" ? SECTIONS.find((s) => s.id === selection.id) : undefined;
    detail = (
      <div className="console-detail">
        <DetailHeader
          crumbs={sec ? [{ label: "Users", onClick: () => setSelection(null) }, { label: sec.label }] : [{ label: "Users" }]}
          actions={
            <button type="button" className="console-primary" onClick={() => setSelection({ kind: "new" })}>
              + New user
            </button>
          }
        />
        <div className="console-detail-body">
          {sec && <p className="settings-help">{sec.about}</p>}
          <p className="settings-help">
            Tenant-owned member identities and their bearer tokens. Each user&rsquo;s <code>access_mode</code> is
            the collaboration dial — <code>tenant</code> (full whole-tenant member) or <code>isolated</code>{" "}
            (sandboxed to their own scope). Minting a token derives its scopes from that dial; the secret is
            shown <strong>once</strong>.
          </p>
        </div>
      </div>
    );
  }

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>Users</h2>
      </div>
      {err && <div className="settings-error">{err}</div>}
      <Splitter
        className="console-split"
        defaultLeftWidth={320}
        minLeftWidth={240}
        minRightWidth={420}
        storageKey="loomcycle.split.users"
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={<PaneRail label="user list" onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">{detail}</div>
      </Splitter>
    </div>
  );
}

// NewUser registers a first-class user. tenant is the admin's topbar focus; a
// tenant operator's own tenant is server-derived and sends none.
function NewUser({
  tenant,
  onCancel,
  onCreated,
}: {
  tenant?: string;
  onCancel: () => void;
  onCreated: (subject: string) => Promise<void>;
}) {
  const [subject, setSubject] = useState("");
  const [displayName, setDisplayName] = useState("");
  const [accessMode, setAccessMode] = useState<(typeof ACCESS_MODES)[number]>("tenant");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (busy) return;
    const s = subject.trim();
    if (!s) {
      setErr("subject is required");
      return;
    }
    setBusy(true);
    setErr("");
    try {
      await createUser({ subject: s, display_name: displayName.trim() || undefined, access_mode: accessMode }, tenant);
      await onCreated(s);
    } catch (e2) {
      setErr(e2 instanceof Error ? e2.message : String(e2));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: "Users", onClick: onCancel }, { label: "new user" }]} />
      <form className="console-detail-body users-form" onSubmit={submit}>
        <label>
          <span>subject (user id)</span>
          <input type="text" value={subject} onChange={(e) => setSubject(e.target.value)} autoFocus />
        </label>
        <label>
          <span>display name (optional)</span>
          <input type="text" value={displayName} onChange={(e) => setDisplayName(e.target.value)} />
        </label>
        <label>
          <span>access mode</span>
          <select value={accessMode} onChange={(e) => setAccessMode(e.target.value as (typeof ACCESS_MODES)[number])}>
            {ACCESS_MODES.map((m) => (
              <option key={m} value={m}>
                {m}
              </option>
            ))}
          </select>
        </label>
        {err && <div className="settings-error">{err}</div>}
        <div className="users-form-buttons">
          <button type="submit" className="console-btn console-primary" disabled={busy}>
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

// UserDetail is one user: its actions in the header (approve, edit, delete — or
// register, for a subject seen only in runs), its record (editable in place), its
// groups and rule lists, and its tokens.
function UserDetail({
  user,
  tenant,
  access,
  accessErr,
  onSelectSection,
  onChanged,
  onDeleted,
}: {
  user: UserSummary;
  // The tenant the list was read from (an admin's topbar focus): every action
  // must address the same tenant, or an admin's acts land in its own tenant and
  // answer "no such user".
  tenant?: string;
  access: AccessSnapshot | null;
  accessErr: string;
  onSelectSection: () => void;
  onChanged: () => Promise<void>;
  onDeleted: () => Promise<void>;
}) {
  const registered = user.registered === true;
  const erased = !!user.erased_at;
  const section = SECTIONS.find((s) => s.id === sectionOf(user))!;
  const [editing, setEditing] = useState(false);
  const [displayName, setDisplayName] = useState(user.display_name ?? "");
  const [accessMode, setAccessMode] = useState(user.access_mode || "tenant");
  const [status, setStatus] = useState(user.status || "active");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");

  // Re-sync drafts when the persisted row changes under us (a refresh).
  useEffect(() => {
    setDisplayName(user.display_name ?? "");
    setAccessMode(user.access_mode || "tenant");
    setStatus(user.status || "active");
  }, [user.display_name, user.access_mode, user.status]);

  const act = async (fn: () => Promise<void>) => {
    setBusy(true);
    setErr("");
    try {
      await fn();
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  const save = () =>
    act(async () => {
      // A pending user leaves pending only through approve, so an unchanged
      // status is not sent back.
      const body: UpdateUserBody = { display_name: displayName, access_mode: accessMode };
      if (status !== user.status) body.status = status;
      await updateUser(user.user_id, body, tenant);
      setEditing(false);
      await onChanged();
    });

  const approve = () =>
    act(async () => {
      const r = await approveUser(user.user_id, fetch, tenant);
      if (!r.ok) throw new Error(r.message);
      await onChanged();
    });

  const register = () =>
    act(async () => {
      await createUser({ subject: user.user_id, access_mode: "tenant" }, tenant);
      await onChanged();
    });

  const remove = () => {
    if (
      !confirm(
        `Delete user "${user.user_id}"? This removes the identity record; their runs/memory are left intact. Existing tokens keep working until revoked.`,
      )
    ) {
      return;
    }
    void act(async () => {
      await deleteUser(user.user_id, tenant);
      await onDeleted();
    });
  };

  let actions;
  if (!registered) {
    actions = (
      <button type="button" className="console-primary" onClick={() => void register()} disabled={busy}>
        Register
      </button>
    );
  } else if (editing) {
    actions = (
      <>
        <button type="button" className="console-primary" onClick={() => void save()} disabled={busy}>
          {busy ? "…" : "Save"}
        </button>
        <button type="button" onClick={() => setEditing(false)} disabled={busy}>
          Cancel
        </button>
      </>
    );
  } else {
    // An erased user is a tombstone the server never re-enables, edits or deletes:
    // offer none of it.
    actions = (
      <>
        {user.status === "pending" && (
          <button type="button" className="console-primary" onClick={() => void approve()} disabled={busy}>
            Approve
          </button>
        )}
        {!erased && (
          <>
            <button type="button" onClick={() => setEditing(true)}>
              Edit
            </button>
            <button type="button" className="danger" onClick={remove} disabled={busy}>
              Delete
            </button>
          </>
        )}
      </>
    );
  }

  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[{ label: section.label, onClick: onSelectSection }, { label: user.display_name || user.user_id, title: user.user_id }]}
        actions={actions}
      />
      <div className="console-detail-body">
        {err && <div className="settings-error">{err}</div>}
        {editing ? (
          <div className="users-form">
            <label>
              <span>display name</span>
              <input type="text" value={displayName} onChange={(e) => setDisplayName(e.target.value)} disabled={busy} />
            </label>
            <label>
              <span>access mode</span>
              <select value={accessMode} onChange={(e) => setAccessMode(e.target.value)} disabled={busy}>
                {ACCESS_MODES.map((m) => (
                  <option key={m} value={m}>
                    {m}
                  </option>
                ))}
              </select>
            </label>
            <label>
              <span>status</span>
              <select value={status} onChange={(e) => setStatus(e.target.value)} disabled={busy}>
                {user.status === "pending" && <option value="pending">pending</option>}
                {STATUSES.map((st) => (
                  <option key={st} value={st}>
                    {st}
                  </option>
                ))}
              </select>
            </label>
          </div>
        ) : (
          <MetaGrid
            rows={[
              ["subject", <code key="s">{user.user_id}</code>],
              ["display name", user.display_name || (registered ? "—" : null)],
              ["access mode", registered ? <code key="a">{user.access_mode}</code> : "unregistered"],
              [
                "status",
                registered ? (
                  <span
                    key="st"
                    className={"status-pill " + (user.status === "active" && !erased ? "status-ok" : "status-retired")}
                  >
                    {erased ? "erased" : user.status}
                  </span>
                ) : null,
              ],
              ["erased", erased ? <time dateTime={user.erased_at}>{user.erased_at}</time> : null],
              ["activity", activityLabel(user)],
              [
                "last run",
                user.last_started_at && !user.last_started_at.startsWith("0001-") ? (
                  <time dateTime={user.last_started_at}>{user.last_started_at}</time>
                ) : null,
              ],
            ]}
          />
        )}

        <div className="console-section-label">groups · access</div>
        {accessErr ? (
          <p className="settings-muted">groups and bindings unavailable: {accessErr}</p>
        ) : (
          <UserAccessCell subject={user.user_id} snap={access} />
        )}

        {registered && <UserTokensPanel subject={user.user_id} disabled={user.status !== "active"} />}
        {!registered && (
          <p className="settings-help">
            This subject ran agents without a user record. Register it to set its access mode and mint tokens
            for it.
          </p>
        )}
      </div>
    </div>
  );
}
