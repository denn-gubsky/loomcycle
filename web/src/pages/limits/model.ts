import type { TokenLimit, WalkGroup } from "../../api";

// The Limits page's model, as pure functions: a budget's key, its section, its
// label, and how close its month-to-date use is to its ceilings — tested without a
// page.

export type LimitScope = "operator" | "tenant" | "user";

// The sections, in order; their names and descriptions are in the catalog
// (i18n/en/cost.ts: cost.limits.scope.<id>.label / .about).
export const SCOPES: { id: LimitScope }[] = [{ id: "operator" }, { id: "tenant" }, { id: "user" }];

// LimitWords are the names a budget with no id of its own shows. The default is
// English; the page passes its own translation.
export interface LimitWords {
  everyTenant: string;
  noSubject: string;
  shared: string;
}

export const EN_LIMIT_WORDS: LimitWords = { everyTenant: "every tenant", noSubject: "(no subject)", shared: "(shared)" };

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
// limitLabelWith gives the page a limitLabel in its own words.
export function limitLabelWith(words: LimitWords): (r: TokenLimit) => string {
  return (r) => {
    if (r.scope === "operator") return words.everyTenant;
    if (r.scope === "user") return r.scope_id || words.noSubject;
    return r.tenant_id || r.scope_id || words.shared;
  };
}

export const limitLabel = limitLabelWith(EN_LIMIT_WORDS);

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

// walkGroupKey identifies a walk group across tenants.
export function walkGroupKey(g: Pick<WalkGroup, "tenant" | "name">): string {
  return `${g.tenant ?? ""}|${g.name}`;
}

// filterWalkGroups keeps the groups whose name or tenant contains q, by name.
export function filterWalkGroups(groups: WalkGroup[], q: string): WalkGroup[] {
  const t = q.trim().toLowerCase();
  return groups
    .filter((g) => !t || [g.name, g.tenant].some((x) => (x ?? "").toLowerCase().includes(t)))
    .sort((a, b) => a.name.localeCompare(b.name) || (a.tenant ?? "").localeCompare(b.tenant ?? ""));
}

// parseMaxRunning reads how many walks may run: a whole number from 1 to 1000,
// undefined for anything else.
export function parseMaxRunning(s: string): number | undefined {
  const t = s.trim();
  const n = /^\d+$/.test(t) ? Number(t) : NaN;
  return n >= 1 && n <= 1000 ? n : undefined;
}
