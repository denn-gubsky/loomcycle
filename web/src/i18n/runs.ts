// The runs area's translator (RFC HQ P8a). A component calls
// `const t = useRunsT();`; code outside React (the terminal's line builder, the
// context-method label) takes a RunsT and defaults to englishRunsT, so its
// callers and unit tests that pass none keep the English.
import { buildState, makeT, useT, type TFunction } from "@loomcycle/i18n";
import { NAMESPACE } from "./en";
import { runs } from "./en/runs";

export type RunsT = TFunction<typeof runs>;

export function useRunsT(): RunsT {
  return useT(NAMESPACE, runs);
}

export const englishRunsT: RunsT = makeT(buildState({}), NAMESPACE, runs);

/** A run status or priority as its wire value names it, translated when the
 *  catalog knows it and shown as it is otherwise. */
export function statusText(t: RunsT, status: string): string {
  return t.dynamic(`runs.status.${status}`, status);
}

export function priorityText(t: RunsT, priority: string): string {
  return t.dynamic(`runs.priority.${priority}`, priority);
}

/** A short age, "5s ago" / "3m ago" / "2h ago"; null past a day, for the
 *  caller to show a date instead. */
export function shortAgo(t: RunsT, ms: number): string | null {
  if (ms < 60_000) return t("runs.time.secondsAgo", { n: Math.floor(ms / 1000) });
  if (ms < 3_600_000) return t("runs.time.minutesAgo", { n: Math.floor(ms / 60_000) });
  if (ms < 86_400_000) return t("runs.time.hoursAgo", { n: Math.floor(ms / 3_600_000) });
  return null;
}

/** A short span ahead, "45s" / "3m" / "2h" / "4d"; "now" once it has passed. */
export function shortSpan(t: RunsT, ms: number): string {
  if (ms <= 0) return t("runs.time.now");
  if (ms < 60_000) return t("runs.time.seconds", { n: Math.floor(ms / 1000) });
  if (ms < 3_600_000) return t("runs.time.minutes", { n: Math.floor(ms / 60_000) });
  if (ms < 86_400_000) return t("runs.time.hours", { n: Math.floor(ms / 3_600_000) });
  return t("runs.time.days", { n: Math.floor(ms / 86_400_000) });
}
