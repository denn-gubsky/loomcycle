import type { ScheduleListEntry, ScheduleStateView } from "../../api";

// The Schedules page's list, as pure functions: which section a schedule sits in,
// what its row's dot says, and when it fires next — kept here so they are tested
// without a page.

export type ScheduleSection = "schedules" | "templates";
export type SourceSwitch = "all" | "dynamic" | "static";

// sectionOf: a schedule the runtime holds (it can fire, be paused, retired) is under
// "schedules", whether a yaml entry also names it or not; a yaml entry the runtime has
// no row for is a template, waiting to be forked.
export function sectionOf(e: ScheduleListEntry): ScheduleSection {
  return e.in_substrate ? "schedules" : "templates";
}

// passesSwitch: the toolbar's all / dynamic / static switch. A schedule both the yaml
// and the runtime name is in both "dynamic" and "static".
export function passesSwitch(e: ScheduleListEntry, s: SourceSwitch): boolean {
  if (s === "dynamic") return e.in_substrate;
  if (s === "static") return e.in_static;
  return true;
}

export function matchesName(e: ScheduleListEntry, q: string): boolean {
  const t = q.trim().toLowerCase();
  return t === "" || e.name.toLowerCase().includes(t);
}

// The Pause action holds a schedule for a century (the admin route's far-future
// paused_until): a pause that far ahead is "until resumed", not a date.
const INDEFINITE_MS = 50 * 365 * 24 * 60 * 60 * 1000;

/** The row texts, in the page's language. ENGLISH_ROWS is the default. */
export interface RowMessages {
  untilResumed(): string;
  until(time: string): string;
  noRuns(): string;
  paused(until: string): string;
  runningNow(): string;
  lastCompleted(): string;
  lastStatus(status: string, error?: string): string;
  due(): string;
  justNow(): string;
  minutes(n: number): string;
  hours(n: number): string;
  days(n: number): string;
  inTime(time: string): string;
  ago(time: string): string;
  pausedShort(): string;
}

export const ENGLISH_ROWS: RowMessages = {
  untilResumed: () => "until resumed",
  until: (time) => `until ${time}`,
  noRuns: () => "no runs yet",
  paused: (until) => `paused ${until}`,
  runningNow: () => "running now",
  lastCompleted: () => "last run completed",
  lastStatus: (status, error) => `last run ${status}${error ? `: ${error}` : ""}`,
  due: () => "due",
  justNow: () => "just now",
  minutes: (n) => `${n}m`,
  hours: (n) => `${n}h`,
  days: (n) => `${n}d`,
  inTime: (time) => `in ${time}`,
  ago: (time) => `${time} ago`,
  pausedShort: () => "paused",
};

/** isPausedUntilResumed: the schedule is held by the Pause action, with no date
 *  it resumes by itself. */
export function isPausedUntilResumed(st: ScheduleStateView | undefined, now: number): boolean {
  const t = st?.paused_until ? Date.parse(st.paused_until) : NaN;
  return !Number.isNaN(t) && t - now > INDEFINITE_MS;
}

// pausedText says how long a schedule is paused: "until resumed" for the Pause
// action's hold, else the time it resumes by itself; "" when it is not paused.
export function pausedText(st: ScheduleStateView | undefined, now: number, m: RowMessages = ENGLISH_ROWS): string {
  const t = st?.paused_until ? Date.parse(st.paused_until) : NaN;
  if (Number.isNaN(t) || t <= now) return "";
  return t - now > INDEFINITE_MS ? m.untilResumed() : m.until(st!.paused_until!);
}

export type StateKind = "paused" | "failed" | "running" | "ok" | "skipped" | "none";

// stateMark is what a row's dot says. Paused wins (nothing fires until it is
// resumed), then a run in flight, then the last run's outcome.
export function stateMark(
  st: ScheduleStateView | undefined,
  now: number,
  m: RowMessages = ENGLISH_ROWS,
): { kind: StateKind; label: string } {
  if (!st) return { kind: "none", label: m.noRuns() };
  const paused = pausedText(st, now, m);
  if (paused) return { kind: "paused", label: m.paused(paused) };
  if ((st.active_runs?.length ?? 0) > 0 || st.last_status === "running") {
    return { kind: "running", label: m.runningNow() };
  }
  switch (st.last_status) {
    case undefined:
    case "":
      return { kind: "none", label: m.noRuns() };
    case "completed":
      return { kind: "ok", label: m.lastCompleted() };
    case "failed":
    case "rejected":
    case "decode_def":
      return { kind: "failed", label: m.lastStatus(st.last_status, st.last_error || undefined) };
    default:
      return { kind: "skipped", label: m.lastStatus(st.last_status) };
  }
}

// relativeTime is a short "in 3h" / "5m ago" for a row's right edge; "" for no time
// or Go's zero time.
export function relativeTime(iso: string | undefined, now: number, m: RowMessages = ENGLISH_ROWS): string {
  if (!iso || iso.startsWith("0001-")) return "";
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return "";
  const d = t - now;
  const abs = Math.abs(d);
  const min = 60_000;
  const hour = 60 * min;
  const day = 24 * hour;
  let n: string;
  if (abs < min) return d >= 0 ? m.due() : m.justNow();
  if (abs < hour) n = m.minutes(Math.round(abs / min));
  else if (abs < day) n = m.hours(Math.round(abs / hour));
  else n = m.days(Math.round(abs / day));
  return d >= 0 ? m.inTime(n) : m.ago(n);
}

// nextFire is a row's right-edge text: when it fires next, or why it will not.
export function nextFire(st: ScheduleStateView | undefined, now: number, m: RowMessages = ENGLISH_ROWS): string {
  if (!st) return "";
  if (pausedText(st, now)) return m.pausedShort();
  // A slot whose time has come waits for the sweeper's next tick: it is due, not past.
  const t = Date.parse(st.next_run_at);
  if (!Number.isNaN(t) && t <= now && !st.next_run_at.startsWith("0001-")) return m.due();
  return relativeTime(st.next_run_at, now, m);
}
