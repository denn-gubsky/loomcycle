import type { ConfigTeamStatus, ConfigTeamsResponse, HealthResponse } from "../../api";
import { englishSystemT, type SystemT } from "../../i18n/system";

// The Health page's arithmetic, kept out of the view so it is tested on its own.

// The tree's selection: the server, the replica list or one replica, the
// configured teams or one team, or the removed items stored definitions name.
export type HealthTarget =
  | { kind: "server" }
  | { kind: "replicas" }
  | { kind: "replica"; id: string }
  | { kind: "teams" }
  | { kind: "team"; name: string }
  | { kind: "removed" };

export function targetKey(t: HealthTarget): string {
  if (t.kind === "replica") return `replica/${t.id}`;
  if (t.kind === "team") return `team/${t.name}`;
  return t.kind;
}

export function parseTargetKey(key: string | null): HealthTarget | null {
  if (!key) return null;
  if (key.startsWith("replica/")) return { kind: "replica", id: key.slice("replica/".length) };
  if (key.startsWith("team/")) return { kind: "team", name: key.slice("team/".length) };
  if (key === "server" || key === "replicas" || key === "teams" || key === "removed") return { kind: key };
  return null;
}

// resolveTarget keeps a remembered selection only while what it names is still
// there; otherwise the page opens on the server.
export function resolveTarget(
  t: HealthTarget | null,
  health: HealthResponse | null,
  teams: ConfigTeamsResponse | null,
): HealthTarget {
  const server: HealthTarget = { kind: "server" };
  if (!t) return server;
  switch (t.kind) {
    case "server":
      return t;
    case "replicas":
      return (health?.replicas?.length ?? 0) > 0 ? t : server;
    case "replica":
      return health?.replicas?.some((r) => r.id === t.id) ? t : server;
    case "teams":
      return teams ? t : server;
    case "team":
      return teams?.teams.some((x) => x.name === t.name) ? t : server;
    case "removed":
      return removedCount(teams) > 0 ? t : server;
  }
}

// A team not written to the shared tier is what an operator comes here for.
export function teamNeedsAttention(t: ConfigTeamStatus): boolean {
  return t.status !== "written";
}

const TEAM_STATUS_TEXT = {
  written: "system.health.teamStatusText.written",
  conflict: "system.health.teamStatusText.conflict",
  not_written: "system.health.teamStatusText.not_written",
} as const satisfies Record<ConfigTeamStatus["status"], string>;

const TEAM_STATUS_LABEL = {
  written: "system.health.teamStatus.written",
  conflict: "system.health.teamStatus.conflict",
  not_written: "system.health.teamStatus.not_written",
} as const satisfies Record<ConfigTeamStatus["status"], string>;

// teamStatusText says what a team's status means; "" for a status a newer
// server adds.
export function teamStatusText(s: ConfigTeamStatus["status"], t: SystemT = englishSystemT): string {
  const key = TEAM_STATUS_TEXT[s];
  return key ? t(key) : "";
}

export function teamStatusLabel(s: ConfigTeamStatus["status"], t: SystemT = englishSystemT): string {
  const key = TEAM_STATUS_LABEL[s];
  return key ? t(key) : s.replace("_", " ");
}

export function teamCounts(teams: ConfigTeamStatus[]): Record<ConfigTeamStatus["status"], number> {
  const n = { written: 0, conflict: 0, not_written: 0 };
  for (const t of teams) n[t.status] += 1;
  return n;
}

// removedCount is how many removed items show: the config lines plus the names
// runs on this replica used.
export function removedCount(teams: ConfigTeamsResponse | null): number {
  const d = teams?.deprecations;
  return (d?.config?.length ?? 0) + (d?.runs?.length ?? 0);
}

// formatUptime renders seconds as the two largest units: "3d 4h", "2h 5m", "42s".
export function formatUptime(seconds: number, t: SystemT = englishSystemT): string {
  const s = Math.max(0, Math.floor(seconds));
  const d = Math.floor(s / 86400);
  const h = Math.floor((s % 86400) / 3600);
  const m = Math.floor((s % 3600) / 60);
  if (d > 0) return t("system.health.uptime.days", { d, h });
  if (h > 0) return t("system.health.uptime.hours", { h, m });
  if (m > 0) return t("system.health.uptime.minutes", { m, s: s % 60 });
  return t("system.health.uptime.seconds", { s });
}

// heartbeatAge says how long ago a replica last checked in, from now.
export function heartbeatAge(at: string, now: Date, t: SystemT = englishSystemT): string {
  const ms = Date.parse(at);
  if (Number.isNaN(ms)) return at;
  return t("system.health.ago", { age: formatUptime((now.getTime() - ms) / 1000, t) });
}
