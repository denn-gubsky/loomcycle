import { useCallback, useEffect, useMemo, useState, type FormEvent } from "react";
import { useFormat } from "@loomcycle/i18n";
import {
  createUser,
  deleteUser,
  listGuests,
  listUsers,
  removeGuest,
  updateUser,
  type Guest,
  type UpdateUserBody,
  type UserSummary,
} from "../api";
import { useFocusTenant } from "../components/Layout";
import Splitter from "../components/Splitter";
import UserAccessCell, { useAccessSnapshot, type AccessSnapshot } from "../components/UserAccessCell";
import { CollapseButton, DetailHeader, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../components/console/parts";
import { approveUser } from "../lib/identityLinks";
import { useAccessT } from "../i18n/access";
import { SECTIONS, activityLabel, groupUsers, sectionOf, sectionText, type UserSection } from "./users/model";
import { GuestForm } from "./users/guests";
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

type Selection = { kind: "user"; id: string } | { kind: "section"; id: UserSection } | { kind: "new" } | { kind: "new-guest" } | null;

export default function UsersView() {
  const t = useAccessT();
  const fmt = useFormat();
  const focusTenant = useFocusTenant();
  const tenant = focusTenant || undefined;
  const [users, setUsers] = useState<UserSummary[] | null>(null);
  // The tenant's guest memberships; null where nobody can be a guest.
  const [guests, setGuests] = useState<Guest[] | null>(null);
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
      // The users show even when the guests could not be read.
      const [resp, found] = await Promise.all([
        listUsers(tenant),
        listGuests(tenant).catch((e: unknown) => {
          setErr(e instanceof Error ? e.message : String(e));
          return null;
        }),
      ]);
      setUsers(resp.users ?? []);
      setGuests(found);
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
  const guestOf = useMemo(() => new Map((guests ?? []).map((g) => [g.subject, g])), [guests]);
  const groupNames = access.snap ? Object.keys(access.snap.idx).sort() : null;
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
          {t("access.users.count", { count: (users ?? []).length })}
        </span>
        <div className="console-toolbar-actions">
          <button
            type="button"
            className="console-btn console-icon-btn"
            onClick={() => void fetchUsers()}
            disabled={loading}
            title={t("access.users.reload")}
            aria-label={t("access.users.reload")}
          >
            ↻
          </button>
          <button
            type="button"
            className="console-btn console-primary"
            onClick={() => setSelection({ kind: "new" })}
            title={t("access.users.newTitle")}
          >
            {t("access.users.new")}
          </button>
          {guests && (
            <button
              type="button"
              className="console-btn"
              onClick={() => setSelection({ kind: "new-guest" })}
              title={t("access.users.guest.newTitle")}
            >
              {t("access.users.guest.new")}
            </button>
          )}
          <CollapseButton label={t("access.users.listLabel")} onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-find" role="search">
        <input
          type="search"
          placeholder={t("access.users.filterPlaceholder")}
          aria-label={t("access.users.filterLabel")}
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
        />
      </div>
      <div className="console-tree-box">
        <ul className="etree" role="tree" aria-label={t("access.users.treeLabel")} onKeyDown={treeKeyDown}>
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
                name={sectionText(sec.id, t).label}
                title={sectionText(sec.id, t).about}
                count={
                  <span className="etree-count" aria-label={t("access.users.count", { count: rows.length })}>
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
                    title={[u.user_id, u.display_name, activityLabel(u, t)].filter(Boolean).join(" — ")}
                    marks={
                      <span className="etree-marks">
                        {/* A guest's subject is long enough to squeeze the name
                            out; its home tenant tells two of a name apart. */}
                        {u.display_name && !guestOf.has(u.user_id) && <span className="console-mark users-subject">{u.user_id}</span>}
                        {guestOf.has(u.user_id) && (
                          <span className={"console-mark" + (guestOf.get(u.user_id)!.live ? "" : " console-mark-warn")}>
                            {t(guestOf.get(u.user_id)!.live ? "access.users.guest.mark" : "access.users.guest.markLapsed")} ·{" "}
                            {guestOf.get(u.user_id)!.home_tenant}
                          </span>
                        )}
                        {u.access_mode === "isolated" && <span className="console-mark">{t("access.users.isolated")}</span>}
                        {u.running_count > 0 && (
                          <span className="console-mark console-mark-warn">
                            {t("access.users.activity.running", { count: u.running_count })}
                          </span>
                        )}
                      </span>
                    }
                    count={
                      <span className="etree-count" aria-label={activityLabel(u, t)}>
                        {fmt.number(u.total_count)}
                      </span>
                    }
                  />
                ))}
              </TreeItem>
            );
          })}
        </ul>
        {users && users.length === 0 && <p className="console-tree-note">{t("access.users.empty")}</p>}
        {filtering && SECTIONS.every((s) => groups[s.id].length === 0) && (users ?? []).length > 0 && (
          <p className="console-tree-note" role="status">
            {t("access.users.noMatch")}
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
  } else if (selection?.kind === "new-guest") {
    detail = (
      <GuestForm
        groups={groupNames}
        tenant={tenant}
        onCancel={() => setSelection(null)}
        onSaved={async (subject) => {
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
        guest={guestOf.get(selectedUser.user_id)}
        groupNames={groupNames}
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
          crumbs={
            sec
              ? [{ label: t("access.users.title"), onClick: () => setSelection(null) }, { label: sectionText(sec.id, t).label }]
              : [{ label: t("access.users.title") }]
          }
          actions={
            <button type="button" className="console-primary" onClick={() => setSelection({ kind: "new" })}>
              {t("access.users.newUser")}
            </button>
          }
        />
        <div className="console-detail-body">
          {sec && <p className="settings-help">{sectionText(sec.id, t).about}</p>}
          <p className="settings-help">
            {t.rich("access.users.about", {
              accessMode: <code>{"access_mode"}</code>,
              tenant: <code>{"tenant"}</code>,
              isolated: <code>{"isolated"}</code>,
              once: <strong>{t("access.users.once")}</strong>,
            })}
          </p>
        </div>
      </div>
    );
  }

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>{t("access.users.title")}</h2>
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
        leftRail={<PaneRail label={t("access.users.listLabel")} onExpand={() => setTreeHidden(false)} />}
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
  const t = useAccessT();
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
      setErr(t("access.users.form.subjectRequired"));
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
      <DetailHeader
        crumbs={[{ label: t("access.users.title"), onClick: onCancel }, { label: t("access.users.form.newCrumb") }]}
      />
      <form className="console-detail-body users-form" onSubmit={submit}>
        <label>
          <span>{t("access.users.form.subject")}</span>
          <input type="text" value={subject} onChange={(e) => setSubject(e.target.value)} autoFocus />
        </label>
        <label>
          <span>{t("access.users.form.displayNameOptional")}</span>
          <input type="text" value={displayName} onChange={(e) => setDisplayName(e.target.value)} />
        </label>
        <label>
          <span>{t("access.users.form.accessMode")}</span>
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
            {busy ? "…" : t("access.users.form.create")}
          </button>
          <button type="button" className="console-btn" onClick={onCancel} disabled={busy}>
            {t("access.users.form.cancel")}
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
  guest,
  groupNames,
  tenant,
  access,
  accessErr,
  onSelectSection,
  onChanged,
  onDeleted,
}: {
  user: UserSummary;
  // Its membership, when the user is a guest of another tenant.
  guest?: Guest;
  groupNames: string[] | null;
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
  const t = useAccessT();
  const fmt = useFormat();
  // A user's status is a wire value; anything newer from the server shows as sent.
  const statusText = (st: string) =>
    st === "active" || st === "disabled" || st === "pending" ? t(`access.users.status.${st}`) : st;
  const registered = user.registered === true;
  const erased = !!user.erased_at;
  const section = SECTIONS.find((s) => s.id === sectionOf(user))!;
  const [editing, setEditing] = useState(false);
  const [editingGuest, setEditingGuest] = useState(false);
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
      !confirm(t("access.users.confirmDelete", { subject: user.user_id }))
    ) {
      return;
    }
    void act(async () => {
      await deleteUser(user.user_id, tenant);
      await onDeleted();
    });
  };

  // A guest is ended, not deleted: its user row stays, disabled, so the work it
  // did here keeps its author.
  const endGuest = () => {
    if (!confirm(t("access.users.guest.confirmRemove", { subject: user.user_id }))) return;
    void act(async () => {
      await removeGuest(user.user_id, tenant);
      await onChanged();
    });
  };

  let actions;
  if (editingGuest) {
    actions = null; // the form has its own buttons
  } else if (!registered) {
    actions = (
      <button type="button" className="console-primary" onClick={() => void register()} disabled={busy}>
        {t("access.users.register")}
      </button>
    );
  } else if (editing) {
    actions = (
      <>
        <button type="button" className="console-primary" onClick={() => void save()} disabled={busy}>
          {busy ? "…" : t("access.users.save")}
        </button>
        <button type="button" onClick={() => setEditing(false)} disabled={busy}>
          {t("access.users.form.cancel")}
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
            {t("access.users.approve")}
          </button>
        )}
        {!erased && (
          <>
            <button type="button" onClick={() => setEditing(true)}>
              {t("access.users.edit")}
            </button>
            {/* The server changes only a standing membership. */}
            {guest?.live && (
              <button type="button" onClick={() => setEditingGuest(true)}>
                {t("access.users.guest.edit")}
              </button>
            )}
            <button type="button" className="danger" onClick={guest ? endGuest : remove} disabled={busy}>
              {guest ? t("access.users.guest.remove") : t("access.users.delete")}
            </button>
          </>
        )}
      </>
    );
  }

  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[{ label: sectionText(section.id, t).label, onClick: onSelectSection }, { label: user.display_name || user.user_id, title: user.user_id }]}
        actions={actions}
      />
      <div className="console-detail-body">
        {err && <div className="settings-error">{err}</div>}
        {guest && editingGuest ? (
          <GuestForm
            guest={guest}
            groups={groupNames}
            tenant={tenant}
            onCancel={() => setEditingGuest(false)}
            onSaved={async () => {
              setEditingGuest(false);
              await onChanged();
            }}
          />
        ) : editing ? (
          <div className="users-form">
            <label>
              <span>{t("access.users.form.displayName")}</span>
              <input type="text" value={displayName} onChange={(e) => setDisplayName(e.target.value)} disabled={busy} />
            </label>
            <label>
              <span>{t("access.users.form.accessMode")}</span>
              <select value={accessMode} onChange={(e) => setAccessMode(e.target.value)} disabled={busy}>
                {ACCESS_MODES.map((m) => (
                  <option key={m} value={m}>
                    {m}
                  </option>
                ))}
              </select>
            </label>
            {/* Disabling a guest ends the membership for good, which Remove says. */}
            {!guest && (
              <label>
                <span>{t("access.users.form.status")}</span>
                <select value={status} onChange={(e) => setStatus(e.target.value)} disabled={busy}>
                  {user.status === "pending" && <option value="pending">{t("access.users.status.pending")}</option>}
                  {STATUSES.map((st) => (
                    <option key={st} value={st}>
                      {statusText(st)}
                    </option>
                  ))}
                </select>
              </label>
            )}
          </div>
        ) : (
          <MetaGrid
            rows={[
              [t("access.users.meta.subject"), <code key="s">{user.user_id}</code>],
              [t("access.users.meta.displayName"), user.display_name || (registered ? "—" : null)],
              [
                t("access.users.meta.accessMode"),
                registered ? <code key="a">{user.access_mode}</code> : t("access.users.unregistered"),
              ],
              [
                t("access.users.meta.status"),
                registered ? (
                  <span
                    key="st"
                    className={"status-pill " + (user.status === "active" && !erased ? "status-ok" : "status-retired")}
                  >
                    {erased ? t("access.users.status.erased") : statusText(user.status ?? "")}
                  </span>
                ) : null,
              ],
              [
                t("access.users.meta.erased"),
                erased ? <time dateTime={user.erased_at}>{fmt.dateTime(user.erased_at!)}</time> : null,
              ],
              [t("access.users.guest.homeTenant"), guest ? <code key="ht">{guest.home_tenant}</code> : null],
              [t("access.users.guest.homeSubject"), guest ? <code key="hs">{guest.home_subject}</code> : null],
              [
                t("access.users.guest.until"),
                !guest ? null : guest.expires_at ? (
                  <time dateTime={guest.expires_at}>{fmt.dateTime(guest.expires_at)}</time>
                ) : (
                  t("access.users.guest.noEnd")
                ),
              ],
              [t("access.users.guest.admittedBy"), guest?.created_by || null],
              [t("access.users.guest.noteLabel"), guest?.note || null],
              [t("access.users.meta.activity"), activityLabel(user, t)],
              [
                t("access.users.meta.lastRun"),
                user.last_started_at && !user.last_started_at.startsWith("0001-") ? (
                  <time dateTime={user.last_started_at}>{fmt.dateTime(user.last_started_at)}</time>
                ) : null,
              ],
            ]}
          />
        )}

        {guest && !guest.live && <p className="settings-help">{t("access.users.guest.lapsedHelp")}</p>}

        <div className="console-section-label">{t("access.users.groupsAccess")}</div>
        {accessErr ? (
          <p className="settings-muted">{t("access.users.accessUnavailable", { error: accessErr })}</p>
        ) : (
          <UserAccessCell subject={user.user_id} snap={access} />
        )}

        {registered && <UserTokensPanel subject={user.user_id} disabled={user.status !== "active"} />}
        {!registered && (
          <p className="settings-help">
            {t("access.users.unregisteredHelp")}
          </p>
        )}
      </div>
    </div>
  );
}
