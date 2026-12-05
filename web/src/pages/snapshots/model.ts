import type { Formatters } from "@loomcycle/i18n";
import type { SnapshotEnvelope, SnapshotListEntry } from "../../api";
import { englishFormat, englishSystemT, type SystemT } from "../../i18n/system";

// The Snapshots page's arithmetic, kept out of the view so it is tested on its own.

export interface SectionCount {
  key: string;
  count: number;
}

export interface CaptureFinding {
  section: string;
  tenant_id?: string;
  name: string;
  def_id?: string;
  field: string;
  detector: string;
}

// The capture's findings are listed on their own, as warnings, not as a section.
const FINDINGS = "capture_findings";

// sectionCounts counts the rows of each envelope section, in envelope order. A
// section is an object holding a version and one or more arrays of rows (the ACL
// section has four: lists, groups, members, bindings); its count is the rows in
// all of them. Nothing else in a section is read, so a section added later counts
// without a change here.
export function sectionCounts(env: SnapshotEnvelope | undefined): SectionCount[] {
  const out: SectionCount[] = [];
  for (const [key, v] of Object.entries(env?.sections ?? {})) {
    if (key === FINDINGS || v === null || typeof v !== "object") continue;
    let count = 0;
    for (const field of Object.values(v as Record<string, unknown>)) {
      if (Array.isArray(field)) count += field.length;
    }
    out.push({ key, count });
  }
  return out;
}

export function captureFindings(env: SnapshotEnvelope | undefined): CaptureFinding[] {
  const s = env?.sections?.[FINDINGS] as { entries?: CaptureFinding[] } | undefined;
  return s?.entries ?? [];
}

// findingText names where a literal-looking credential was found: never the value.
export function findingText(f: CaptureFinding, t: SystemT = englishSystemT): string {
  const where = [f.tenant_id && t("system.snapshots.finding.tenant", { tenant: f.tenant_id }), f.name]
    .filter(Boolean)
    .join(" / ");
  return t("system.snapshots.finding.text", { section: f.section, where, field: f.field, detector: f.detector });
}

export function displayName(s: SnapshotListEntry): string {
  return s.label?.trim() || s.id;
}

// shortTime renders a timestamp for a list row: the time today, the date otherwise.
export function shortTime(iso: string, now: Date = new Date()): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  const pad = (n: number) => String(n).padStart(2, "0");
  const sameDay = d.getFullYear() === now.getFullYear() && d.getMonth() === now.getMonth() && d.getDate() === now.getDate();
  if (sameDay) return `${pad(d.getHours())}:${pad(d.getMinutes())}`;
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`;
}

// formatBytes renders a byte count. Bounded at TiB so an unexpectedly large
// snapshot never scales into a unit that hides it; anything over ~1 PiB was
// captured wrongly somewhere and the operator wants to see the raw value.
// The number is written the page's locale's way, the unit as the catalog says.
export function formatBytes(n: number, t: SystemT = englishSystemT, fmt: Formatters = englishFormat): string {
  const fixed = (v: number, digits: number) =>
    fmt.number(v, { minimumFractionDigits: digits, maximumFractionDigits: digits, useGrouping: false });
  if (n < 1024) return t("system.snapshots.bytes.b", { n: fixed(n, 0) });
  if (n < 1024 ** 2) return t("system.snapshots.bytes.kib", { n: fixed(n / 1024, 1) });
  if (n < 1024 ** 3) return t("system.snapshots.bytes.mib", { n: fixed(n / 1024 ** 2, 1) });
  if (n < 1024 ** 4) return t("system.snapshots.bytes.gib", { n: fixed(n / 1024 ** 3, 2) });
  return t("system.snapshots.bytes.tib", { n: fixed(n / 1024 ** 4, 2) });
}
