import type { TranscriptEvent } from "../api";

const STREAMED = new Set(["text", "thinking", "tool_call"]);

// The rows that come only once the model calls before them are over. Mirrors
// internal/attempts (Go): a row that can arrive while a model streams, a limit
// for one, is not here.
const SETTLES = new Set([
  "user_input", "usage", "tool_result", "done", "error", "retry", "provider_fallback",
  "turn_cancelled", "steer", "awaiting_input", "awaiting_review", "awaiting_children",
  "children_note", "hook_decision", "context_compaction", "context_recap",
]);

const typeOf = (row: TranscriptEvent): string => row.event?.type ?? row.type;

/** Whether a row says that what the model call before it had streamed is void:
 *  the call broke, and the turn was asked for again. */
export function discardsAttempt(row: TranscriptEvent): boolean {
  switch (typeOf(row)) {
    case "retry":
      return row.event?.retry?.discards_attempt === true;
    case "provider_fallback":
      return row.event?.fallback?.discards_attempt === true;
    default:
      return false;
  }
}

/** The rows without a voided attempt's text, thinking and tool calls, so the
 *  start of an answer is not shown twice. The row that voided them stays. */
export function withoutVoidedAttempts(rows: TranscriptEvent[]): TranscriptEvent[] {
  if (!rows.some(discardsAttempt)) return rows;
  const out: TranscriptEvent[] = [];
  let settled = 0; // rows of out before the current model call's
  for (const row of rows) {
    if (discardsAttempt(row)) {
      const kept = out.slice(settled).filter((r) => !STREAMED.has(typeOf(r)));
      out.splice(settled, out.length - settled, ...kept);
    }
    out.push(row);
    if (SETTLES.has(typeOf(row))) settled = out.length;
  }
  return out;
}
