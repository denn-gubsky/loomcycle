import { describe, expect, it } from "vitest";
import {
  formatUptime,
  heartbeatAge,
  parseTargetKey,
  removedCount,
  resolveTarget,
  targetKey,
  teamCounts,
} from "./model";

const replica = { id: "r1", hostname: "h", started_at: "2026-01-01T00:00:00Z", last_heartbeat_at: "2026-01-01T00:00:00Z", version: "v1" };

describe("health model", () => {
  it("round-trips every target through its key", () => {
    for (const t of [
      { kind: "server" },
      { kind: "replicas" },
      { kind: "replica", id: "r/1" },
      { kind: "teams" },
      { kind: "team", name: "sdlc" },
      { kind: "removed" },
    ] as const) {
      expect(parseTargetKey(targetKey(t))).toEqual(t);
    }
    expect(parseTargetKey("nonsense")).toBeNull();
    expect(parseTargetKey(null)).toBeNull();
  });

  it("falls back to the server when the remembered item is gone", () => {
    const health = { ok: true, replicas: [replica] };
    const teams = { teams: [{ name: "sdlc", status: "written" as const }] };
    expect(resolveTarget({ kind: "replica", id: "r1" }, health, teams)).toEqual({ kind: "replica", id: "r1" });
    expect(resolveTarget({ kind: "replica", id: "r2" }, health, teams)).toEqual({ kind: "server" });
    expect(resolveTarget({ kind: "team", name: "sdlc" }, health, teams)).toEqual({ kind: "team", name: "sdlc" });
    expect(resolveTarget({ kind: "team", name: "x" }, health, teams)).toEqual({ kind: "server" });
    expect(resolveTarget({ kind: "teams" }, health, null)).toEqual({ kind: "server" });
    expect(resolveTarget({ kind: "removed" }, health, teams)).toEqual({ kind: "server" });
    expect(resolveTarget({ kind: "replicas" }, { ok: true }, teams)).toEqual({ kind: "server" });
    expect(resolveTarget(null, health, teams)).toEqual({ kind: "server" });
  });

  it("counts teams by status and removed items across config and runs", () => {
    expect(
      teamCounts([
        { name: "a", status: "written" },
        { name: "b", status: "conflict" },
        { name: "c", status: "not_written" },
        { name: "d", status: "written" },
      ]),
    ).toEqual({ written: 2, conflict: 1, not_written: 1 });
    expect(removedCount(null)).toBe(0);
    expect(removedCount({ teams: [], deprecations: { config: ["x"], runs: [{ kind: "tool", name: "Bash", count: 2 }] } })).toBe(2);
  });

  it("formats uptime as its two largest units", () => {
    expect(formatUptime(42)).toBe("42s");
    expect(formatUptime(125)).toBe("2m 5s");
    expect(formatUptime(7500)).toBe("2h 5m");
    expect(formatUptime(3 * 86400 + 4 * 3600 + 59)).toBe("3d 4h");
    expect(heartbeatAge("2026-01-01T00:00:00Z", new Date("2026-01-01T00:00:30Z"))).toBe("30s ago");
  });
});
