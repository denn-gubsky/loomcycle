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

// pausedText says how long a schedule is paused: "until resumed" for the Pause
// action's hold, else the time it resumes by itself; "" when it is not paused.
export function pausedText(st: ScheduleStateView | undefined, now: number): string {
  const t = st?.paused_until ? Date.parse(st.paused_until) : NaN;
  if (Number.isNaN(t) || t <= now) return "";
  return t - now > INDEFINITE_MS ? "until resumed" : `until ${st!.paused_until}`;
}

export type StateKind = "paused" | "failed" | "running" | "ok" | "skipped" | "none";

// stateMark is what a row's dot says. Paused wins (nothing fires until it is
// resumed), then a run in flight, then the last run's outcome.
export function stateMark(st: ScheduleStateView | undefined, now: number): { kind: StateKind; label: string } {
  if (!st) return { kind: "none", label: "no runs yet" };
  const paused = pausedText(st, now);
  if (paused) return { kind: "paused", label: `paused ${paused}` };
  if ((st.active_runs?.length ?? 0) > 0 || st.last_status === "running") {
    return { kind: "running", label: "running now" };
  }
  switch (st.last_status) {
    case undefined:
    case "":
      return { kind: "none", label: "no runs yet" };
    case "completed":
      return { kind: "ok", label: "last run completed" };
    case "failed":
    case "rejected":
    case "decode_def":
      return { kind: "failed", label: `last run ${st.last_status}${st.last_error ? `: ${st.last_error}` : ""}` };
    default:
      return { kind: "skipped", label: `last run ${st.last_status}` };
  }
}

// relativeTime is a short "in 3h" / "5m ago" for a row's right edge; "" for no time
// or Go's zero time.
export function relativeTime(iso: string | undefined, now: number): string {
  if (!iso || iso.startsWith("0001-")) return "";
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return "";
  const d = t - now;
  const abs = Math.abs(d);
  const min = 60_000;
  const hour = 60 * min;
  const day = 24 * hour;
  let n: string;
  if (abs < min) return d >= 0 ? "due" : "just now";
  if (abs < hour) n = `${Math.round(abs / min)}m`;
  else if (abs < day) n = `${Math.round(abs / hour)}h`;
  else n = `${Math.round(abs / day)}d`;
  return d >= 0 ? `in ${n}` : `${n} ago`;
}

// nextFire is a row's right-edge text: when it fires next, or why it will not.
export function nextFire(st: ScheduleStateView | undefined, now: number): string {
  if (!st) return "";
  if (pausedText(st, now)) return "paused";
  // A slot whose time has come waits for the sweeper's next tick: it is due, not past.
  const t = Date.parse(st.next_run_at);
  if (!Number.isNaN(t) && t <= now && !st.next_run_at.startsWith("0001-")) return "due";
  return relativeTime(st.next_run_at, now);
}
