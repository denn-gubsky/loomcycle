import type {
  DiffOntologyReleasesResult,
  OntologyDiffSide,
  OntologyEntryDiff,
  OntologyEntryState,
  OntologyRelease,
} from "../api";
import { ApiError } from "./apiError";
import type { KnowledgeT } from "../i18n/knowledge";
import { englishKnowledgeT } from "./ontologyText";

// The ontology page's Releases tab (RFC GQ P3.7): how a release and a diff
// between two of them read. Pure, so the wording an operator decides from is
// tested without mounting the page.

/** What took the release, in the operator's words (English). */
export function releaseReasonLabel(reason: string): string {
  return releaseReasonIn(reason, englishKnowledgeT);
}

/** releaseReasonLabel in the page's language. */
export function releaseReasonIn(reason: string, tr: KnowledgeT): string {
  switch (reason) {
    case "confirm":
      return tr("knowledge.ontology.releases.reason.confirm");
    case "apply":
      return tr("knowledge.ontology.releases.reason.apply");
    case "rollback":
      return tr("knowledge.ontology.releases.reason.rollback");
    case "catch_up":
      return tr("knowledge.ontology.releases.reason.catchUp");
    default:
      return reason || tr("knowledge.ontology.releases.reason.unknown");
  }
}

/** created_at (unix nanoseconds) as "YYYY-MM-DD HH:MM UTC". The value is past a
 *  JS number's exact range, so it is display only; minute precision survives. */
export function releaseTime(ns: number): string {
  if (!Number.isFinite(ns) || ns <= 0) return "—";
  const iso = new Date(Math.floor(ns / 1e6)).toISOString();
  return `${iso.slice(0, 10)} ${iso.slice(11, 16)} UTC`;
}

/** One side of a diff, named. */
export function diffSideLabel(side: OntologyDiffSide, tr: KnowledgeT = englishKnowledgeT): string {
  return side.current
    ? tr("knowledge.ontology.diff.inForce")
    : tr("knowledge.ontology.diff.release", { seq: String(side.seq ?? "?") });
}

/** The release before seq in a newest-first list, or undefined for the oldest kept. */
export function previousRelease(releases: OntologyRelease[], seq: number): OntologyRelease | undefined {
  return releases.filter((r) => r.seq < seq).sort((a, b) => b.seq - a.seq)[0];
}

/** One field of an entry that differs: its label and its value on each side
 *  ("" where the side has none). */
export interface DiffLine {
  field: string;
  before: string;
  after: string;
}

/** One entry of the diff as the tab shows it. */
export interface DiffRow {
  chunkId: string;
  kind: string;
  change: OntologyEntryDiff["change"];
  /** The entry's name on the To side, or the From side for a removed one. */
  name: string;
  /** What differs, before and after. An added entry lists what it declares
   *  (before ""); a removed one what it declared (after ""). */
  lines: DiffLine[];
}

function parentText(s: OntologyEntryState, tr: KnowledgeT): string {
  if (s.parent_name) return s.parent_name;
  return s.parent ? s.parent : tr("knowledge.ontology.diff.top");
}

function statusText(s: OntologyEntryState, tr: KnowledgeT): string {
  return s.status ? s.status : tr("knowledge.ontology.diff.statusInForce");
}

// canonical is a value's JSON with object keys sorted, so two directive values
// that differ only in key order compare equal.
function canonical(v: unknown): string {
  if (v === undefined) return "";
  if (v === null || typeof v !== "object") return JSON.stringify(v);
  if (Array.isArray(v)) return `[${v.map(canonical).join(",")}]`;
  const o = v as Record<string, unknown>;
  return `{${Object.keys(o)
    .sort()
    .map((k) => `${JSON.stringify(k)}:${canonical(o[k])}`)
    .join(",")}}`;
}

function directiveValue(v: unknown, tr: KnowledgeT): string {
  if (v === undefined) return "";
  if (typeof v === "string") return v;
  if (v === true) return tr("knowledge.ontology.diff.yes");
  if (Array.isArray(v) && v.every((x) => typeof x === "string")) return v.join(", ");
  return canonical(v);
}

/** The directives that differ, one line per key (`@key`), keys sorted. A key
 *  only one side has reads "" on the other. */
export function directiveLines(
  before: Record<string, unknown> | null | undefined,
  after: Record<string, unknown> | null | undefined,
  tr: KnowledgeT = englishKnowledgeT,
): DiffLine[] {
  const b = before ?? {};
  const a = after ?? {};
  const keys = Array.from(new Set([...Object.keys(b), ...Object.keys(a)])).sort();
  return keys
    .filter((k) => canonical(b[k]) !== canonical(a[k]))
    .map((k) => ({ field: `@${k}`, before: directiveValue(b[k], tr), after: directiveValue(a[k], tr) }));
}

// declared lists what one side of an added or removed entry declares, so the
// operator sees the whole entry rather than only its name.
function declared(s: OntologyEntryState, side: "before" | "after", tr: KnowledgeT): DiffLine[] {
  const put = (field: string, value: string): DiffLine =>
    side === "after" ? { field, before: "", after: value } : { field, before: value, after: "" };
  const lines: DiffLine[] = [put(tr("knowledge.ontology.diff.field.name"), s.name)];
  if (s.parent || s.parent_name) lines.push(put(tr("knowledge.ontology.diff.field.under"), parentText(s, tr)));
  if (s.status) lines.push(put(tr("knowledge.ontology.diff.field.status"), s.status));
  if (s.meaning) lines.push(put(tr("knowledge.ontology.diff.field.meaning"), s.meaning));
  const dirs =
    side === "after" ? directiveLines(undefined, s.directives, tr) : directiveLines(s.directives, undefined, tr);
  return lines.concat(dirs);
}

/** diffRows turns the server's diff into what the tab renders: per entry, the
 *  fields that changed with their before and after. Only the fields the
 *  server lists in `changed` are shown for a changed entry, so an unchanged
 *  meaning is not repeated on a rename. */
export function diffRows(d: DiffOntologyReleasesResult, tr: KnowledgeT = englishKnowledgeT): DiffRow[] {
  return (d.changes ?? []).map((c) => {
    const name = c.after?.name ?? c.before?.name ?? c.chunk_id;
    const row: DiffRow = { chunkId: c.chunk_id, kind: c.kind, change: c.change, name, lines: [] };
    if (c.change === "added" && c.after) {
      row.lines = declared(c.after, "after", tr);
      return row;
    }
    if (c.change === "removed" && c.before) {
      row.lines = declared(c.before, "before", tr);
      return row;
    }
    const b = c.before;
    const a = c.after;
    if (!b || !a) return row;
    for (const what of c.changed ?? []) {
      switch (what) {
        case "renamed":
          row.lines.push({ field: tr("knowledge.ontology.diff.field.name"), before: b.name, after: a.name });
          break;
        case "moved":
          row.lines.push({ field: tr("knowledge.ontology.diff.field.under"), before: parentText(b, tr), after: parentText(a, tr) });
          break;
        case "kind":
          // The diff carries the To side's kind only.
          row.lines.push({
            field: tr("knowledge.ontology.diff.field.kind"),
            before: tr("knowledge.ontology.diff.anotherKind"),
            after: c.kind,
          });
          break;
        case "status":
          row.lines.push({ field: tr("knowledge.ontology.diff.field.status"), before: statusText(b, tr), after: statusText(a, tr) });
          break;
        case "meaning":
          row.lines.push({ field: tr("knowledge.ontology.diff.field.meaning"), before: b.meaning ?? "", after: a.meaning ?? "" });
          break;
        case "directives":
          row.lines.push(...directiveLines(b.directives, a.directives, tr));
          break;
      }
    }
    return row;
  });
}

/** What happened to one entry, in the operator's words. */
export function diffChangeLabel(change: OntologyEntryDiff["change"], tr: KnowledgeT = englishKnowledgeT): string {
  switch (change) {
    case "added":
      return tr("knowledge.ontology.diff.change.added");
    case "removed":
      return tr("knowledge.ontology.diff.change.removed");
    case "changed":
      return tr("knowledge.ontology.diff.change.changed");
    case "erased":
      return tr("knowledge.ontology.diff.change.erased");
    default:
      return change;
  }
}

/** "2 changed, 1 added, 0 removed", or "no differences". */
export function diffSummary(d: DiffOntologyReleasesResult, tr: KnowledgeT = englishKnowledgeT): string {
  const cs = d.changes ?? [];
  if (cs.length === 0) return tr("knowledge.ontology.diff.none");
  const n = (k: OntologyEntryDiff["change"]) => cs.filter((c) => c.change === k).length;
  const erased = n("erased");
  const vars = { changed: n("changed"), added: n("added"), removed: n("removed"), erased };
  return erased > 0 ? tr("knowledge.ontology.diff.summaryErased", vars) : tr("knowledge.ontology.diff.summary", vars);
}

/** Whether an error is the server refusing the caller the releases (403): an
 *  operator's read, refused to a member and to an operator held to the run plane. */
export function releasesRefused(e: unknown): boolean {
  return e instanceof ApiError && e.status === 403;
}

/** The server's own sentence from a refusal: an api.ts error reads
 *  "403 Forbidden: <body>", and the body is JSON with an `error` field. */
export function refusalText(e: unknown): string {
  if (!(e instanceof Error)) return "";
  const body = e.message.replace(/^\d{3} [^:]*: /, "");
  try {
    const parsed: unknown = JSON.parse(body);
    if (parsed && typeof parsed === "object" && typeof (parsed as { error?: unknown }).error === "string") {
      return (parsed as { error: string }).error;
    }
  } catch {
    // not JSON: the body text is the sentence
  }
  return body;
}
