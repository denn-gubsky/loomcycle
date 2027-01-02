import type { AuthGuardAttack, AuthGuardView } from "../api";

// What the banner says about the alarms nobody marked as seen (RFC JB §8.1).
export interface AttackNotice {
  /** Attacks with an unseen alarm, a running one first. */
  attacks: AuthGuardAttack[];
  /** Right secrets that came from a caught address. */
  leaks: number;
  /** Teams whose message was acknowledged without a result. */
  stoppedTeams: string[];
  /** Why the latest alarm email was not sent. */
  emailError?: string;
  /** Every unseen alarm, for "Seen". */
  alarmIDs: string[];
  blocking: boolean;
}

export function attackNotice(v: AuthGuardView | null): AttackNotice | null {
  const unseen = (v?.alarms ?? []).filter((a) => !a.seen_at);
  if (!v || unseen.length === 0) return null;
  const ids = new Set(unseen.map((a) => a.attack_id).filter(Boolean));
  return {
    attacks: v.attacks.filter((a) => ids.has(a.id)).sort((a, b) => Number(b.running) - Number(a.running)),
    leaks: unseen.filter((a) => a.kind === "caught_source_real_credential").length,
    stoppedTeams: [...new Set(unseen.filter((a) => a.kind === "team_walk_stopped").map((a) => a.target))],
    emailError: v.email?.last?.state === "failed" ? v.email.last.error || "failed" : undefined,
    alarmIDs: unseen.map((a) => a.id),
    blocking: v.blocking,
  };
}
