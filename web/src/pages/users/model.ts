import type { UserSummary } from "../../api";

// The Users page's model, as pure functions: which section a user sits in, the
// filter, and the labels its rows read — tested without a page.

export type UserSection = "pending" | "active" | "disabled" | "erased" | "unregistered";

export const SECTIONS: { id: UserSection; label: string; about: string }[] = [
  { id: "pending", label: "pending", about: "Signed up and waiting for an operator to approve them." },
  { id: "active", label: "active", about: "Registered members who can sign in and use their tokens." },
  { id: "disabled", label: "disabled", about: "Registered members turned off: no sign-in, no new tokens." },
  { id: "erased", label: "erased", about: "Tombstones of an erased subject: never re-enabled, edited or deleted." },
  {
    id: "unregistered",
    label: "seen in runs",
    about: "Subjects that ran agents without a user record. Register one to manage it here.",
  },
];

export function sectionOf(u: UserSummary): UserSection {
  if (u.registered !== true) return "unregistered";
  if (u.erased_at) return "erased";
  if (u.status === "pending") return "pending";
  if (u.status === "disabled") return "disabled";
  return "active";
}

export function matchesUser(u: UserSummary, q: string): boolean {
  const t = q.trim().toLowerCase();
  return t === "" || u.user_id.toLowerCase().includes(t) || (u.display_name ?? "").toLowerCase().includes(t);
}

// groupUsers sorts the users the filter keeps into their sections, by subject.
export function groupUsers(users: UserSummary[], q: string): Record<UserSection, UserSummary[]> {
  const out: Record<UserSection, UserSummary[]> = { pending: [], active: [], disabled: [], erased: [], unregistered: [] };
  for (const u of users) if (matchesUser(u, q)) out[sectionOf(u)].push(u);
  for (const k of Object.keys(out) as UserSection[]) out[k].sort((a, b) => a.user_id.localeCompare(b.user_id));
  return out;
}

export function activityLabel(u: UserSummary): string {
  if (u.running_count > 0) return `${u.running_count} running`;
  return `${u.total_count.toLocaleString("en-US")} run${u.total_count === 1 ? "" : "s"}`;
}

// tokenStatusLabel says why a token is dead: an operator revoked it, or its
// lifetime ran out. A revoked token that would also have expired by now reads
// as revoked, since that is what ended it first.
export function tokenStatusLabel(t: { active: boolean; retired_at?: string; expires_at?: string }): string {
  if (t.active) return "active";
  if (!t.retired_at && t.expires_at) return "expired";
  if (t.retired_at && t.expires_at && Date.parse(t.expires_at) < Date.parse(t.retired_at)) return "expired";
  return "revoked";
}
