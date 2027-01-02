import { useCallback, useEffect, useState } from "react";
import { Link } from "react-router-dom";
import { useFormat } from "@loomcycle/i18n";
import { type AuthGuardView, getAuthGuard, markAuthAlarmSeen } from "../api";
import { useWebT } from "../i18n";
import { attackNotice } from "../lib/signInAttacks";

// Somebody is guessing credentials from many addresses, a right secret came
// from an address that was guessing (RFC JB §8.1), or a subscribed team's message
// was given up on. Rendered for an admin only:
// an attack crosses tenants. It stays until an admin presses "Seen", which is
// kept on the server, so it then goes for every admin.
const POLL_MS = 30_000;

// AUTH_GUARD_CHANGED is dispatched on window when a page or this banner marks
// an alarm, so that the other re-reads at once.
export const AUTH_GUARD_CHANGED = "loomcycle:auth-guard-changed";

export default function SignInAttackBanner() {
  const t = useWebT();
  const fmt = useFormat();
  const [view, setView] = useState<AuthGuardView | null>(null);
  const [busy, setBusy] = useState(false);
  const [failed, setFailed] = useState(false);

  const poll = useCallback(async () => {
    try {
      setView(await getAuthGuard());
    } catch {
      // No store, or an older server. An alarm already on the page stays.
    }
  }, []);

  useEffect(() => {
    void poll();
    const timer = setInterval(poll, POLL_MS);
    window.addEventListener(AUTH_GUARD_CHANGED, poll);
    return () => {
      clearInterval(timer);
      window.removeEventListener(AUTH_GUARD_CHANGED, poll);
    };
  }, [poll]);

  const notice = attackNotice(view);
  if (!notice) return null;

  const seen = async () => {
    setBusy(true);
    setFailed(false);
    try {
      for (const id of notice.alarmIDs) await markAuthAlarmSeen(id);
    } catch {
      setFailed(true);
    }
    setBusy(false);
    window.dispatchEvent(new Event(AUTH_GUARD_CHANGED));
  };

  return (
    <div className="sign-in-attack-banner" role="alert">
      <div>
        {notice.attacks.map((a) => (
          <p key={a.id}>
            <strong>{t(a.running ? "banner.attack.running" : "banner.attack.ended")}</strong>{" "}
            {t("banner.attack.figures", {
              since: fmt.dateTime(a.started_at, "medium"),
              surfaces: a.surfaces.join(", "),
              guesses: fmt.number(a.guesses),
              sources: fmt.number(a.sources),
            })}
          </p>
        ))}
        {notice.attacks.length > 0 && !notice.blocking && <p>{t("banner.attack.observe")}</p>}
        {notice.leaks > 0 && (
          <p>
            <strong>{t("banner.attack.leak", { count: notice.leaks })}</strong> {t("banner.attack.leakAdvice")}
          </p>
        )}
        {notice.stoppedTeams.length > 0 && (
          <p>
            <strong>{t("banner.attack.teamStopped")}</strong> {t("banner.attack.teamStoppedAdvice", { teams: notice.stoppedTeams.join("; ") })}
          </p>
        )}
        {notice.emailError && <p>{t("banner.attack.emailFailed", { error: notice.emailError })}</p>}
        {failed && <p>{t("banner.attack.seenFailed")}</p>}
      </div>
      <div className="sign-in-attack-actions">
        <Link to="/sign-in-attacks">{t("banner.attack.view")}</Link>
        <button type="button" className="console-btn" disabled={busy} onClick={() => void seen()}>
          {t("banner.attack.seen")}
        </button>
      </div>
    </div>
  );
}
