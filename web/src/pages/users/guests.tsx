import { useState, type FormEvent } from "react";
import { admitGuest, updateGuest, type Guest, type UpdateGuestBody } from "../../api";
import { DetailHeader } from "../../components/console/parts";
import { useAccessT } from "../../i18n/access";
import { expiryToRFC3339 } from "../../lib/cryptoKeys";

// Guests on the Users page (RFC IP P3): admitting a user of another tenant, and
// changing the membership of one who is here. A guest's record, groups and
// tokens are the ordinary user's and stay on its page.

const ACCESS_MODES = ["tenant", "isolated"] as const;

/** An RFC 3339 instant as a datetime-local value, in the browser's time. */
export function localInput(iso?: string): string {
  if (!iso) return "";
  const d = new Date(iso);
  return new Date(d.getTime() - d.getTimezoneOffset() * 60_000).toISOString().slice(0, 16);
}

/** The PATCH body for what the form changed; a field left alone is not sent,
 *  so saving a note neither rounds the expiry nor asks for group rights. */
export function guestChanges(
  g: Guest,
  form: { groups: string[]; expires: string; note: string },
): UpdateGuestBody | "bad_expiry" {
  const body: UpdateGuestBody = {};
  const before = g.groups ?? [];
  if (form.groups.length !== before.length || form.groups.some((n) => !before.includes(n))) body.groups = form.groups;
  if (form.expires !== localInput(g.expires_at)) {
    const at = expiryToRFC3339(form.expires);
    if (at === null) return "bad_expiry";
    body.expires_at = at ?? null;
  }
  if (form.note.trim() !== g.note) body.note = form.note.trim();
  return body;
}

/** GuestForm admits a person, or changes `guest`'s membership. */
export function GuestForm({
  guest,
  groups: known,
  tenant,
  onCancel,
  onSaved,
}: {
  guest?: Guest;
  // The tenant's groups; null when they could not be read.
  groups: string[] | null;
  tenant?: string;
  onCancel: () => void;
  onSaved: (subject: string) => Promise<void>;
}) {
  const t = useAccessT();
  const [homeTenant, setHomeTenant] = useState("");
  const [homeSubject, setHomeSubject] = useState("");
  const [accessMode, setAccessMode] = useState<(typeof ACCESS_MODES)[number]>("tenant");
  const [groups, setGroups] = useState<string[]>(guest?.groups ?? []);
  const [expires, setExpires] = useState(localInput(guest?.expires_at));
  const [note, setNote] = useState(guest?.note ?? "");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");

  // A group the guest is in but the list lacks must stay visible, or saving
  // would look like it kept a group nobody can see.
  const options = [...new Set([...(known ?? []), ...(guest?.groups ?? [])])].sort();

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (busy) return;
    if (!guest && (!homeTenant.trim() || !homeSubject.trim())) {
      setErr(t("access.users.guest.homeRequired"));
      return;
    }
    setBusy(true);
    setErr("");
    try {
      let subject: string;
      if (guest) {
        const body = guestChanges(guest, { groups, expires, note });
        if (body === "bad_expiry") throw new Error(t("access.users.guest.badExpiry"));
        if (Object.keys(body).length > 0) await updateGuest(guest.subject, body, tenant);
        subject = guest.subject;
      } else {
        const at = expiryToRFC3339(expires);
        if (at === null) throw new Error(t("access.users.guest.badExpiry"));
        const admitted = await admitGuest(
          {
            home_tenant: homeTenant.trim(),
            home_subject: homeSubject.trim(),
            access_mode: accessMode,
            groups: groups.length ? groups : undefined,
            expires_at: at,
            note: note.trim() || undefined,
          },
          tenant,
        );
        subject = admitted.subject;
      }
      await onSaved(subject);
    } catch (e2) {
      setErr(e2 instanceof Error ? e2.message : String(e2));
    } finally {
      setBusy(false);
    }
  };

  const form = (
    <form className={guest ? "users-form" : "console-detail-body users-form"} onSubmit={submit}>
      {!guest && (
        <>
          <p className="settings-help">{t("access.users.guest.about")}</p>
          <label>
            <span>{t("access.users.guest.homeTenant")}</span>
            <input type="text" value={homeTenant} onChange={(e) => setHomeTenant(e.target.value)} autoFocus />
          </label>
          <label>
            <span>{t("access.users.guest.homeSubject")}</span>
            <input type="text" value={homeSubject} onChange={(e) => setHomeSubject(e.target.value)} />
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
        </>
      )}
      {options.length > 0 && (
        <div className="acl-except" role="group" aria-label={t("access.users.guest.groups")}>
          <span className="settings-muted">{t("access.users.guest.groups")}</span>
          {options.map((g) => (
            <label key={g}>
              <input
                type="checkbox"
                checked={groups.includes(g)}
                onChange={(e) => setGroups((cur) => (e.target.checked ? [...cur, g] : cur.filter((n) => n !== g)))}
              />
              <code>{g}</code>
            </label>
          ))}
        </div>
      )}
      <label>
        <span>{t("access.users.guest.expires")}</span>
        <input type="datetime-local" value={expires} onChange={(e) => setExpires(e.target.value)} />
      </label>
      <label>
        <span>{t("access.users.guest.note")}</span>
        <input type="text" value={note} maxLength={500} onChange={(e) => setNote(e.target.value)} />
      </label>
      {err && <div className="settings-error">{err}</div>}
      <div className="users-form-buttons">
        <button type="submit" className="console-btn console-primary" disabled={busy}>
          {busy ? "…" : guest ? t("access.users.save") : t("access.users.guest.admit")}
        </button>
        <button type="button" className="console-btn" onClick={onCancel} disabled={busy}>
          {t("access.users.form.cancel")}
        </button>
      </div>
    </form>
  );
  if (guest) return form;
  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: t("access.users.title"), onClick: onCancel }, { label: t("access.users.guest.newCrumb") }]} />
      {form}
    </div>
  );
}
