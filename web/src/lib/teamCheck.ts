import type { TeamDraftIssue, TeamDraftVerification } from "../api";
import { keepOwnDefinitionRemovals } from "./teamLocal";
import { keepWalkHookRemoval } from "./teamHooks";

/** forkOverlayFor is what "Save new version" sends for an edited team: the
 *  edit, with every walk hook, variable list, local kind or cap the operator
 *  removed sent as a clear. Check sends the same, so it judges the save the
 *  button would make — not the text as typed. */
export function forkOverlayFor(loadedDef: unknown, edited: unknown): unknown {
  return keepOwnDefinitionRemovals(loadedDef, keepWalkHookRemoval(loadedDef, edited));
}

export type CheckTone = "ok" | "warn" | "error";

/** The verdict's text, in the page's language. ENGLISH_CHECK is the default. */
export interface CheckMessages {
  refused(n: number): string;
  unrunnable(n: number): string;
  noChanges(notes: string): string;
  ready(notes: string): string;
  /** " (2 notes)" after the verdict, or "" for none. */
  notes(n: number): string;
}

export const ENGLISH_CHECK: CheckMessages = {
  refused: (n) => `A save would be refused: ${n} problem${n === 1 ? "" : "s"} to fix.`,
  unrunnable: (n) => `It would save, but a walk could not run it: ${n} problem${n === 1 ? "" : "s"}.`,
  noChanges: (notes) => `No changes from the deployed version — nothing to save${notes}.`,
  ready: (notes) => `Ready to save${notes}.`,
  notes: (n) => (n > 0 ? ` (${n} note${n === 1 ? "" : "s"})` : ""),
};

/** checkVerdict is the one-line answer a check leads with. */
export function checkVerdict(r: TeamDraftVerification, m: CheckMessages = ENGLISH_CHECK): { tone: CheckTone; text: string } {
  const count = (sev: TeamDraftIssue["severity"]) => r.issues.filter((i) => i.severity === sev).length;
  const notes = m.notes(count("advisory"));
  if (!r.valid) return { tone: "error", text: m.refused(count("refused")) };
  if (!r.runnable) return { tone: "warn", text: m.unrunnable(count("unrunnable")) };
  if (r.matches) return { tone: "ok", text: m.noChanges(notes) };
  return { tone: "ok", text: m.ready(notes) };
}
