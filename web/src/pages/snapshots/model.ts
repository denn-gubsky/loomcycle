import type { SnapshotEnvelope, SnapshotListEntry } from "../../api";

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
export function findingText(f: CaptureFinding): string {
  const where = [f.tenant_id && `tenant ${f.tenant_id}`, f.name].filter(Boolean).join(" / ");
  return `${f.section}: ${where}, field ${f.field} (${f.detector})`;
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
export function formatBytes(n: number): string {
  if (n < 1024) return `${n} B`;
  if (n < 1024 ** 2) return `${(n / 1024).toFixed(1)} KiB`;
  if (n < 1024 ** 3) return `${(n / 1024 ** 2).toFixed(1)} MiB`;
  if (n < 1024 ** 4) return `${(n / 1024 ** 3).toFixed(2)} GiB`;
  return `${(n / 1024 ** 4).toFixed(2)} TiB`;
}
