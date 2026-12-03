// transfer.ts — the explorer's "copy / move" of a document or a folder's
// documents into another scope (the Document tool's copy_documents and
// move_documents). Pure: the request the dialog sends and the lines it shows,
// kept apart from the component so both are tested without a DOM.

import { buildState, makeT } from "@loomcycle/i18n";
import type { DocScope } from "../types";
import { NAMESPACE, en, type EnKey } from "../i18n/en";

// The dialog's words come from the catalog. The pure functions here say which
// message and with what (TransferMessage); the dialog renders them with its
// translator, and the string forms (transferProblem, transferSummary) render
// them in English, as the tests and any other caller read them.
type Vars = Readonly<Record<string, string | number>>;
export type TransferMessage = { key: EnKey; vars?: Vars };
// A summary line; `code` marks a line of identifiers (a refused document, a
// relation left outside the set), shown as code.
export type TransferLine = TransferMessage & { code?: boolean };
type Translate = (key: EnKey, vars?: Vars) => string;
const englishT: Translate = makeT(buildState({}), NAMESPACE, en);

export type TransferOp = "copy" | "move";

// TransferRequest is what the dialog asks for. A document is named by id (its
// own path names no folder to list); a folder by its path, every document at or
// under it. `from` → `to` rewrites the names on the way.
export interface TransferRequest {
  op: TransferOp;
  scope: DocScope;
  toScope: DocScope;
  documentId?: string;
  underPath?: string;
  from: string;
  to: string;
  dropDangling?: boolean;
  dryRun: boolean;
  expectCount?: number;
}

export interface TransferRefusal {
  document_id: string;
  code: string;
  detail?: string;
}

export interface TransferDangling {
  statement_id: string;
  kind: string;
  from: string;
  to: string;
  outside: "from" | "to" | "evidence" | string;
}

// TransferResult is the answer of both ops, dry run or not. Fields a call did
// not produce are absent.
export interface TransferResult {
  dry_run: boolean;
  documents: { id: string; new_id?: string; paths: string[]; resumed?: boolean }[];
  counts: Record<string, number>;
  refused: TransferRefusal[];
  refused_count?: number;
  dangling: TransferDangling[];
  dangling_count: number;
  blocked_by?: string;
  dropped?: number;
  moved?: string[];
  to_finish?: string[];
  unfinished?: { document_id: string; code: string; detail?: string }[];
  name_failures?: { document_id: string; path: string; error: string }[];
  body_failures?: number;
  statements_failed?: number;
  statement_error?: string;
}

// transferInput is the Document tool input for a request.
export function transferInput(r: TransferRequest): Record<string, unknown> {
  const input: Record<string, unknown> = {
    op: r.op === "copy" ? "copy_documents" : "move_documents",
    scope: r.scope,
    to_scope: r.toScope,
    dry_run: r.dryRun,
  };
  if (r.documentId) input.document_ids = [r.documentId];
  if (r.underPath) input.under_path = r.underPath;
  const from = trimSlash(r.from);
  const to = trimSlash(r.to);
  if (from && to && from !== to) input.path_map = { [from]: to };
  if (r.op === "move") {
    if (r.dropDangling) input.dangling = "drop";
    if (!r.dryRun) input.expect_count = r.expectCount ?? 0;
  }
  return input;
}

// transferProblemMessage is why a request cannot be sent, or null.
export function transferProblemMessage(r: TransferRequest): TransferMessage | null {
  const to = r.to.trim();
  if (!to.startsWith("/")) return { key: "transfer.problem.slash" };
  if (r.op === "move" && r.toScope === r.scope) return { key: "transfer.problem.moveSameScope" };
  if (r.op === "copy" && r.toScope === r.scope && trimSlash(to) === trimSlash(r.from)) {
    return { key: "transfer.problem.copySamePath" };
  }
  return null;
}

// transferProblem is transferProblemMessage as text.
export function transferProblem(r: TransferRequest, t: Translate = englishT): string | null {
  const m = transferProblemMessage(r);
  return m ? t(m.key, m.vars) : null;
}

// transferLines is the lines the dialog shows for an answer: what will happen
// (a dry run) or what did (a real call), then what stands in the way. `parts`
// is filled by transferLineText, which renders the counts it lists.
export function transferLines(op: TransferOp, res: TransferResult): TransferLine[] {
  const c = res.counts ?? {};
  const n = c.documents ?? 0;
  const lines: TransferLine[] = [];
  if (res.dry_run) {
    lines.push({ key: op === "copy" ? "transfer.sum.wouldCopy" : "transfer.sum.wouldMove", vars: { count: n } });
    if (res.to_finish?.length) lines.push({ key: "transfer.sum.toFinish", vars: { count: res.to_finish.length } });
  } else if (op === "move") {
    lines.push({ key: "transfer.sum.moved", vars: { count: res.moved?.length ?? 0 } });
  } else {
    lines.push({ key: "transfer.sum.copied", vars: { count: n } });
  }
  const refused = res.refused_count ?? res.refused?.length ?? 0;
  if (refused > 0) {
    lines.push({ key: "transfer.sum.refused", vars: { count: refused } });
    for (const r of res.refused ?? []) {
      lines.push(
        r.detail
          ? { key: "transfer.sum.refusedLineDetail", vars: { id: r.document_id, code: r.code, detail: r.detail }, code: true }
          : { key: "transfer.sum.refusedLine", vars: { id: r.document_id, code: r.code }, code: true },
      );
    }
  }
  if (res.dangling_count > 0) {
    const count = res.dangling_count;
    if (op === "copy") lines.push({ key: "transfer.sum.staysBehind", vars: { count } });
    else if (res.dropped !== undefined) lines.push({ key: "transfer.sum.dropped", vars: { count: res.dropped } });
    else if (res.blocked_by === "dangling_relations") lines.push({ key: "transfer.sum.blocked", vars: { count } });
    else lines.push({ key: "transfer.sum.willDrop", vars: { count } });
    for (const d of res.dangling ?? []) {
      lines.push({
        key: "transfer.sum.danglingLine",
        vars: { kind: d.kind, from: d.from, to: d.to, outside: d.outside },
        code: true,
      });
    }
  }
  for (const u of res.unfinished ?? []) {
    lines.push(
      u.detail
        ? { key: "transfer.sum.unfinishedDetail", vars: { id: u.document_id, code: u.code, detail: u.detail } }
        : { key: "transfer.sum.unfinished", vars: { id: u.document_id, code: u.code } },
    );
  }
  for (const f of res.name_failures ?? []) {
    lines.push({ key: "transfer.sum.noName", vars: { path: f.path, id: f.document_id, error: f.error } });
  }
  if (res.body_failures) lines.push({ key: "transfer.sum.bodyFailures", vars: { count: res.body_failures } });
  if (res.statements_failed) {
    lines.push(
      res.statement_error
        ? { key: "transfer.sum.statementsFailedError", vars: { count: res.statements_failed, error: res.statement_error } }
        : { key: "transfer.sum.statementsFailed", vars: { count: res.statements_failed } },
    );
  }
  return lines;
}

// transferLineText renders one line: a line whose message names {parts} gets
// the answer's counts, each with its own plural.
export function transferLineText(line: TransferLine, res: TransferResult, t: Translate = englishT): string {
  const c = res.counts ?? {};
  const parts = [
    t("transfer.parts.chunks", { count: c.chunks ?? 0 }),
    t("transfer.parts.revisions", { count: c.revisions ?? 0 }),
    t("transfer.parts.relations", { count: c.statements ?? 0 }),
    t("transfer.parts.images", { count: c.assets ?? 0 }),
  ].join(", ");
  return t(line.key, { ...line.vars, parts });
}

// transferSummary is the lines in English, a code line indented by two spaces.
export function transferSummary(op: TransferOp, res: TransferResult, t: Translate = englishT): string[] {
  return transferLines(op, res).map((l) => (l.code ? "  " : "") + transferLineText(l, res, t));
}

// transferBlocked: the real call would be refused as the dry run stands.
export function transferBlocked(op: TransferOp, res: TransferResult, dropDangling: boolean): boolean {
  if (op === "move" && res.dangling_count > 0 && !dropDangling) return true;
  return (res.counts?.documents ?? 0) === 0 && !(res.to_finish?.length ?? 0);
}

// trimSlash drops trailing slashes, keeping a lone "/". A loop, not /\/+$/: that
// regex backtracks polynomially on a long run of slashes not at the end.
function trimSlash(p: string): string {
  const t = p.trim();
  let end = t.length;
  while (end > 1 && t[end - 1] === "/") end--;
  return t.slice(0, end);
}
