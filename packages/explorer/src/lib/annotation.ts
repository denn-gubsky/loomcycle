import type { Annotation, AnnotationEdit, AnnotationLevel, BrowseScope, DocScope } from "../types";
import type { ExplorerDataLayer } from "./dataLayer";
import { buildState, makeT } from "@loomcycle/i18n";
import { NAMESPACE, en, type EnKey } from "../i18n/en";

// The helpers below run outside React, so they say what to show as a catalog
// key and its values; a component renders it with its translator, and the
// English wrappers (annotationDraftProblem, writtenByLabel) with englishT.
type Vars = Readonly<Record<string, string | number>>;

/** A message from the package's catalog, or text that is data (an id). */
export type AnnotationMessage = { key: EnKey; vars?: Vars } | { text: string };

type Translate = (key: EnKey, vars?: Vars) => string;

const englishT: Translate = makeT(buildState({}), NAMESPACE, en);

/** The message as text, through `t` (a component's translator, or English). */
export function annotationText(m: AnnotationMessage, t: Translate = englishT): string {
  return "text" in m ? m.text : t(m.key, m.vars);
}

// Annotations live only in the tenant scope: the runtime refuses to write one
// anywhere else and reads return nothing. The viewer therefore makes no call at
// all for another scope rather than asking a question whose answer is known.
export function annotationsApply(scope: DocScope): boolean {
  return scope === "tenant";
}

// The runtime's length caps, in characters (Unicode code points, as the runtime
// counts them). The editor checks them before sending so an over-long draft is
// named in place instead of coming back as a refusal.
export const BRIEF_MAX_CHARS = 240;
export const ABSTRACT_MAX_CHARS = 2000;

const LEVELS: readonly AnnotationLevel[] = ["branch", "document", "path", "scheme", "concept", "class"];

function isLevel(v: unknown): v is AnnotationLevel {
  return typeof v === "string" && (LEVELS as readonly string[]).includes(v);
}

// usableAnnotations keeps the records that describe `chunkId` and carry a
// brief, ordered branch → document → path. A record that would render as an
// empty panel is dropped, not padded: nothing here is ever written in place of
// a missing record.
export function usableAnnotations(records: unknown, chunkId: string): Annotation[] {
  if (!Array.isArray(records)) return [];
  return records
    .filter(
      (r): r is Annotation =>
        !!r &&
        typeof r === "object" &&
        (r as Annotation).chunk_id === chunkId &&
        isLevel((r as Annotation).level) &&
        typeof (r as Annotation).brief === "string" &&
        (r as Annotation).brief.trim() !== "",
    )
    .sort((a, b) => LEVELS.indexOf(a.level) - LEVELS.indexOf(b.level));
}

// loadAnnotations fetches a chunk's records. It answers [] without a call when
// the scope holds no annotations or the data layer cannot read them.
export async function loadAnnotations(
  data: Pick<ExplorerDataLayer, "documentGetAnnotation">,
  chunkId: string,
  scope: DocScope,
  browse?: BrowseScope,
): Promise<Annotation[]> {
  if (!annotationsApply(scope) || !data.documentGetAnnotation || !chunkId) return [];
  const resp = await data.documentGetAnnotation(chunkId, scope, browse);
  return usableAnnotations(resp?.annotations, chunkId);
}

// annotationLevelFor is the level a new annotation of a chunk takes: the root
// chunk stands for the whole document, any other chunk is a branch.
export function annotationLevelFor(isRoot: boolean): AnnotationLevel {
  return isRoot ? "document" : "branch";
}

// codePoints counts characters the way the runtime does (a surrogate pair is
// one character, not two).
export function codePoints(s: string): number {
  return [...s].length;
}

// annotationDraftMessage says what is wrong with an edit before it is sent, or
// undefined when it can go. The caps are passed as text so they read as the
// runtime states them ("2000", not "2,000").
export function annotationDraftMessage(brief: string, abstract: string): AnnotationMessage | undefined {
  if (brief.trim() === "") return { key: "annotation.briefRequired" };
  if (codePoints(brief) > BRIEF_MAX_CHARS) return { key: "annotation.briefTooLong", vars: { max: String(BRIEF_MAX_CHARS) } };
  if (abstract.trim() === "") return { key: "annotation.abstractRequired" };
  if (codePoints(abstract) > ABSTRACT_MAX_CHARS) {
    return { key: "annotation.abstractTooLong", vars: { max: String(ABSTRACT_MAX_CHARS) } };
  }
  return undefined;
}

// annotationDraftProblem is annotationDraftMessage in English.
export function annotationDraftProblem(brief: string, abstract: string): string | undefined {
  const m = annotationDraftMessage(brief, abstract);
  return m && annotationText(m);
}

// setAnnotationInput is the wire input of an operator's edit: always a manual
// record (the background walk then leaves it alone), and never an inputs hash,
// so the runtime stores the hash of the text as it is now.
export function setAnnotationInput(edit: AnnotationEdit, scope: DocScope): Record<string, unknown> {
  return {
    op: "set_annotation",
    scope,
    id: edit.id,
    level: edit.level,
    brief: edit.brief.trim(),
    abstract: edit.abstract.trim(),
    manual: true,
  };
}

// writtenByMessage renders a record's writer for the provenance line.
export function writtenByMessage(writtenBy: string | undefined): AnnotationMessage | undefined {
  if (!writtenBy) return undefined;
  if (writtenBy.startsWith("run:")) return { key: "annotation.writtenByRun", vars: { run: writtenBy.slice(4) } };
  if (writtenBy.startsWith("principal:")) return { text: writtenBy.slice(10) };
  return { text: writtenBy };
}

// writtenByLabel is writtenByMessage in English.
export function writtenByLabel(writtenBy: string | undefined): string | undefined {
  const m = writtenByMessage(writtenBy);
  return m && annotationText(m);
}

// writtenAtLabel renders the write time with `format` (a component passes its
// locale's formatter; the default is the browser's locale); an unparseable
// value is shown as the runtime sent it.
export function writtenAtLabel(
  writtenAt: string | undefined,
  format: (ms: number) => string = (ms) => new Date(ms).toLocaleString(),
): string | undefined {
  if (!writtenAt) return undefined;
  const t = Date.parse(writtenAt);
  return Number.isNaN(t) ? writtenAt : format(t);
}

// ANNOTATION_ENTRY is the reserved Path name of a folder's annotation document.
export const ANNOTATION_ENTRY = "_annotation";
