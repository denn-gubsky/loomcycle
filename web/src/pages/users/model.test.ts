import { describe, expect, it } from "vitest";
import type { UserSummary } from "../../api";
import { activityLabel, groupUsers, sectionOf, tokenStatusLabel } from "./model";

const u = (user_id: string, over: Partial<UserSummary> = {}): UserSummary => ({
  user_id,
  running_count: 0,
  total_count: 0,
  last_started_at: "",
  registered: true,
  status: "active",
  access_mode: "tenant",
  ...over,
});

describe("sectionOf", () => {
  it("sorts users by status, an erased tombstone and a run-only subject apart", () => {
    expect(sectionOf(u("a"))).toBe("active");
    expect(sectionOf(u("a", { status: "pending" }))).toBe("pending");
    expect(sectionOf(u("a", { status: "disabled" }))).toBe("disabled");
    expect(sectionOf(u("a", { status: "disabled", erased_at: "2026-01-01T00:00:00Z" }))).toBe("erased");
    expect(sectionOf(u("http-admin", { registered: false, status: undefined }))).toBe("unregistered");
  });
});

describe("groupUsers", () => {
  const users = [u("zed"), u("dev2", { display_name: "Developer 2" }), u("new", { status: "pending" })];
  it("groups and sorts by subject", () => {
    const g = groupUsers(users, "");
    expect(g.active.map((x) => x.user_id)).toEqual(["dev2", "zed"]);
    expect(g.pending.map((x) => x.user_id)).toEqual(["new"]);
  });
  it("filters on the subject or the display name, ignoring case", () => {
    expect(groupUsers(users, " developer ").active.map((x) => x.user_id)).toEqual(["dev2"]);
    expect(groupUsers(users, "ZED").active.map((x) => x.user_id)).toEqual(["zed"]);
  });
});

describe("labels", () => {
  it("says running runs first, else the total", () => {
    expect(activityLabel(u("a", { running_count: 2, total_count: 9 }))).toBe("2 running");
    expect(activityLabel(u("a", { total_count: 27927 }))).toBe("27,927 runs");
    expect(activityLabel(u("a", { total_count: 1 }))).toBe("1 run");
  });
  it("tells a revoked token from an expired one", () => {
    expect(tokenStatusLabel({ active: true })).toBe("active");
    expect(tokenStatusLabel({ active: false, expires_at: "2026-01-01T00:00:00Z" })).toBe("expired");
    expect(tokenStatusLabel({ active: false, retired_at: "2026-01-02T00:00:00Z" })).toBe("revoked");
    expect(
      tokenStatusLabel({ active: false, retired_at: "2026-02-01T00:00:00Z", expires_at: "2026-01-01T00:00:00Z" }),
    ).toBe("expired");
  });
});
