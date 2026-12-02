import { describe, expect, it } from "vitest";
import type { ScheduleListEntry, ScheduleStateView } from "../../api";
import { matchesName, nextFire, passesSwitch, pausedText, relativeTime, sectionOf, stateMark } from "./rows";

const NOW = Date.parse("2026-12-02T12:00:00Z");

function entry(over: Partial<ScheduleListEntry>): ScheduleListEntry {
  return { name: "nightly", source: "dynamic-only", in_static: false, in_substrate: true, ...over };
}

function st(over: Partial<ScheduleStateView>): ScheduleStateView {
  return { def_id: "def_1", next_run_at: "2026-12-02T15:00:00Z", ...over };
}

describe("sectionOf", () => {
  it("puts a schedule the runtime holds under schedules, yaml or not", () => {
    expect(sectionOf(entry({}))).toBe("schedules");
    expect(sectionOf(entry({ source: "both", in_static: true }))).toBe("schedules");
  });
  it("puts a yaml-only entry under templates", () => {
    expect(sectionOf(entry({ source: "static-only", in_static: true, in_substrate: false }))).toBe("templates");
  });
});

describe("passesSwitch", () => {
  const both = entry({ source: "both", in_static: true });
  const yaml = entry({ source: "static-only", in_static: true, in_substrate: false });
  it("keeps a schedule both name under dynamic and under static", () => {
    expect(passesSwitch(both, "dynamic")).toBe(true);
    expect(passesSwitch(both, "static")).toBe(true);
  });
  it("keeps a yaml-only template out of dynamic", () => {
    expect(passesSwitch(yaml, "dynamic")).toBe(false);
    expect(passesSwitch(yaml, "all")).toBe(true);
  });
});

describe("matchesName", () => {
  it("matches a trimmed substring, ignoring case", () => {
    expect(matchesName(entry({ name: "KB-annotator" }), "  annot ")).toBe(true);
    expect(matchesName(entry({ name: "memory" }), "annot")).toBe(false);
  });
});

describe("stateMark", () => {
  it("says paused while paused_until is ahead, over a failed last run", () => {
    expect(stateMark(st({ paused_until: "2026-12-03T00:00:00Z", last_status: "failed" }), NOW).kind).toBe("paused");
  });
  it("ignores a paused_until in the past", () => {
    expect(stateMark(st({ paused_until: "2026-12-01T00:00:00Z", last_status: "completed" }), NOW).kind).toBe("ok");
  });
  it("says running while a run is in flight", () => {
    expect(stateMark(st({ last_status: "completed", active_runs: [{ def_id: "d", run_id: "r", slot_at: "", started_at: "" }] }), NOW).kind).toBe(
      "running",
    );
  });
  it("says failed for a failed or rejected run, with the error in the label", () => {
    const m = stateMark(st({ last_status: "failed", last_error: "boom" }), NOW);
    expect(m.kind).toBe("failed");
    expect(m.label).toContain("boom");
    expect(stateMark(st({ last_status: "rejected" }), NOW).kind).toBe("failed");
  });
  it("says skipped for a skipped slot, and none before any run", () => {
    expect(stateMark(st({ last_status: "skipped_overlap" }), NOW).kind).toBe("skipped");
    expect(stateMark(st({}), NOW).kind).toBe("none");
    expect(stateMark(undefined, NOW).kind).toBe("none");
  });
});

describe("relativeTime", () => {
  it("reads ahead and behind in minutes, hours and days", () => {
    expect(relativeTime("2026-12-02T12:20:00Z", NOW)).toBe("in 20m");
    expect(relativeTime("2026-12-02T15:00:00Z", NOW)).toBe("in 3h");
    expect(relativeTime("2026-11-30T12:00:00Z", NOW)).toBe("2d ago");
    expect(relativeTime("2026-12-02T12:00:20Z", NOW)).toBe("due");
  });
  it("is empty for no time, a bad time, and Go's zero time", () => {
    expect(relativeTime(undefined, NOW)).toBe("");
    expect(relativeTime("nope", NOW)).toBe("");
    expect(relativeTime("0001-01-01T00:00:00Z", NOW)).toBe("");
  });
});

describe("nextFire", () => {
  it("says paused rather than a time while paused", () => {
    expect(nextFire(st({ paused_until: "2026-12-03T00:00:00Z" }), NOW)).toBe("paused");
    expect(nextFire(st({}), NOW)).toBe("in 3h");
    expect(nextFire(st({ next_run_at: "2026-12-02T11:00:00Z" }), NOW)).toBe("due");
    expect(nextFire(undefined, NOW)).toBe("");
  });
});

describe("pausedText", () => {
  it("reads the Pause action's century-long hold as until resumed", () => {
    expect(pausedText(st({ paused_until: "2126-11-08T17:08:19Z" }), NOW)).toBe("until resumed");
    expect(stateMark(st({ paused_until: "2126-11-08T17:08:19Z" }), NOW).label).toBe("paused until resumed");
  });
  it("gives a near resume time as a date, and nothing once it has passed", () => {
    expect(pausedText(st({ paused_until: "2026-12-03T00:00:00Z" }), NOW)).toBe("until 2026-12-03T00:00:00Z");
    expect(pausedText(st({ paused_until: "2026-12-01T00:00:00Z" }), NOW)).toBe("");
    expect(pausedText(undefined, NOW)).toBe("");
  });
});
