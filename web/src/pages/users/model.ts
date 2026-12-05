import type { UserSummary } from "../../api";
import { englishAccessT, type AccessT } from "../../i18n/access";

// The Users page's model, as pure functions: which section a user sits in, the
// filter, and the labels its rows read — tested without a page.

export type UserSection = "pending" | "active" | "disabled" | "erased" | "unregistered";

// A section's label and help text are catalog keys (access.users.section.<id>
// and .about); `label` / `about` here are their English, for code and tests that
// read the table without a translator.
export const SECTIONS: { id: UserSection; label: string; about: string }[] = (
  ["pending", "active", "disabled", "erased", "unregistered"] as const
).map((id) => ({
  id,
  label: englishAccessT(`access.users.section.${id}`),
  about: englishAccessT(`access.users.section.${id}.about`),
}));

/** A section's label and help text in the page's language. */
export function sectionText(id: UserSection, t: AccessT = englishAccessT): { label: string; about: string } {
  return { label: t(`access.users.section.${id}`), about: t(`access.users.section.${id}.about`) };
}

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

export function activityLabel(u: UserSummary, t: AccessT = englishAccessT): string {
  if (u.running_count > 0) return t("access.users.activity.running", { count: u.running_count });
  return t("access.users.activity.runs", { count: u.total_count });
}

// tokenStatusLabel says why a token is dead: an operator revoked it, or its
// lifetime ran out. A revoked token that would also have expired by now reads
// as revoked, since that is what ended it first.
export type TokenStatus = "active" | "expired" | "revoked";

export function tokenStatus(t: { active: boolean; retired_at?: string; expires_at?: string }): TokenStatus {
  if (t.active) return "active";
  if (!t.retired_at && t.expires_at) return "expired";
  if (t.retired_at && t.expires_at && Date.parse(t.expires_at) < Date.parse(t.retired_at)) return "expired";
  return "revoked";
}

export function tokenStatusLabel(
  tok: { active: boolean; retired_at?: string; expires_at?: string },
  t: AccessT = englishAccessT,
): string {
  return t(`access.users.tokens.status.${tokenStatus(tok)}`);
}
