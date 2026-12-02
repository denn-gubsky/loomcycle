import type { TokenLimit } from "../../api";

// The Limits page's model, as pure functions: a budget's key, its section, its
// label, and how close its month-to-date use is to its ceilings — tested without a
// page.

export type LimitScope = "operator" | "tenant" | "user";

export const SCOPES: { id: LimitScope; label: string; about: string }[] = [
  { id: "operator", label: "operator", about: "The whole runtime's monthly budget: every tenant's runs together." },
  { id: "tenant", label: "tenants", about: "One tenant's monthly budget: every run in it." },
  { id: "user", label: "users", about: "One user's monthly budget, within a tenant." },
];

// limitKey uniquely identifies a budget across tenants and scopes (an admin's list
// can hold same-scope rows for many tenants).
export function limitKey(r: Pick<TokenLimit, "tenant_id" | "scope" | "scope_id">): string {
  return `${r.tenant_id ?? ""}|${r.scope}|${r.scope_id ?? ""}`;
}

export function scopeOf(r: TokenLimit): LimitScope {
  return r.scope === "operator" || r.scope === "user" ? r.scope : "tenant";
}

// limitLabel is a row's name: the user (and its tenant), the tenant, or the
// operator-wide budget.
export function limitLabel(r: TokenLimit): string {
  if (r.scope === "operator") return "every tenant";
  if (r.scope === "user") return r.scope_id || "(no subject)";
  return r.tenant_id || r.scope_id || "(shared)";
}

export type LimitState = "ok" | "soft" | "hard" | "none";

// limitState: past the hard ceiling the next run is refused; past the soft one a
// warning is raised; "none" when neither ceiling is set.
export function limitState(r: Pick<TokenLimit, "used" | "soft_limit" | "hard_limit">): LimitState {
  if (r.hard_limit != null && r.used >= r.hard_limit) return "hard";
  if (r.soft_limit != null && r.used >= r.soft_limit) return "soft";
  if (r.hard_limit == null && r.soft_limit == null) return "none";
  return "ok";
}

// usedShare is the month's use as a share of the hard ceiling (else the soft one),
// clamped to [0, 1]; null with no ceiling.
export function usedShare(r: Pick<TokenLimit, "used" | "soft_limit" | "hard_limit">): number | null {
  const cap = r.hard_limit ?? r.soft_limit;
  if (cap == null || cap <= 0) return null;
  return Math.max(0, Math.min(1, r.used / cap));
}

export function groupLimits(rows: TokenLimit[], q: string): Record<LimitScope, TokenLimit[]> {
  const t = q.trim().toLowerCase();
  const out: Record<LimitScope, TokenLimit[]> = { operator: [], tenant: [], user: [] };
  for (const r of rows) {
    if (t && ![r.tenant_id, r.scope_id].some((x) => (x ?? "").toLowerCase().includes(t))) continue;
    out[scopeOf(r)].push(r);
  }
  for (const k of Object.keys(out) as LimitScope[]) {
    out[k].sort((a, b) => limitLabel(a).localeCompare(limitLabel(b)) || (a.tenant_id ?? "").localeCompare(b.tenant_id ?? ""));
  }
  return out;
}

// ceilingText is a stored ceiling as its field shows it: the exact K/M/G shorthand
// when there is one (100M, 500K), else the plain number; "" for unlimited.
export function ceilingText(n: number | null | undefined): string {
  if (n == null) return "";
  for (const [unit, mult] of [["G", 1e9], ["M", 1e6], ["K", 1e3]] as const) {
    if (n >= mult && n % mult === 0) return `${n / mult}${unit}`;
  }
  return String(n);
}
