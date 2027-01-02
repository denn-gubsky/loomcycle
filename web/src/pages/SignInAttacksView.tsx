import { useCallback, useEffect, useState } from "react";
import { useFormat } from "@loomcycle/i18n";
import {
  type AuthGuardAlarm,
  type AuthGuardEmailState,
  type AuthGuardView,
  getAuthGuard,
  markAuthAlarmSeen,
  releaseAuthSource,
  sendAuthGuardTestEmail,
} from "../api";
import { AUTH_GUARD_CHANGED } from "../components/SignInAttackBanner";
import ErrorNotice from "../components/ErrorNotice";
import { MetaGrid } from "../components/console/parts";
import { useSystemT, type SystemT } from "../i18n/system";

// SignInAttacksView (/sign-in-attacks): what the auth guard found (RFC JB §8),
// and the settings of its alarm email. The settings are read-only: they are in
// the config file, and the password in an environment variable.
const POLL_MS = 15_000;

const KIND = {
  attack_started: "system.attacks.kind.attack_started",
  attack_ended: "system.attacks.kind.attack_ended",
  caught_source_real_credential: "system.attacks.kind.caught_source_real_credential",
  team_walk_stopped: "system.attacks.kind.team_walk_stopped",
} as const;

const EMAIL_STATE = {
  pending: "system.attacks.emailState.pending",
  sending: "system.attacks.emailState.sending",
  sent: "system.attacks.emailState.sent",
  failed: "system.attacks.emailState.failed",
} as const;

function emailText(t: SystemT, e: AuthGuardEmailState | undefined): string {
  if (!e) return "—";
  const state = EMAIL_STATE[e.state] ? t(EMAIL_STATE[e.state]) : e.state;
  return e.error ? `${state}: ${e.error}` : state;
}

export default function SignInAttacksView() {
  const t = useSystemT();
  const fmt = useFormat();
  const [view, setView] = useState<AuthGuardView | null>(null);
  const [err, setErr] = useState<unknown>(null);
  const [note, setNote] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const when = (at: string | undefined) => (at ? fmt.dateTime(at, "medium") : "—");

  const load = useCallback(async () => {
    try {
      setView(await getAuthGuard());
    } catch (e) {
      setErr(e);
    }
  }, []);

  useEffect(() => {
    void load();
    const timer = setInterval(load, POLL_MS);
    window.addEventListener(AUTH_GUARD_CHANGED, load);
    return () => {
      clearInterval(timer);
      window.removeEventListener(AUTH_GUARD_CHANGED, load);
    };
  }, [load]);

  const act = async (fn: () => Promise<string | null>) => {
    setBusy(true);
    setErr(null);
    setNote(null);
    try {
      setNote(await fn());
    } catch (e) {
      setErr(e);
    }
    setBusy(false);
    window.dispatchEvent(new Event(AUTH_GUARD_CHANGED));
  };

  const release = (id: string, address: string | undefined) => {
    if (!window.confirm(t("system.attacks.confirmRelease", { address: address || id }))) return;
    void act(async () => {
      await releaseAuthSource(id);
      return t("system.attacks.released");
    });
  };

  const test = () =>
    void act(async () => {
      const r = await sendAuthGuardTestEmail();
      return r.refused > 0
        ? t("system.attacks.testPartly", { count: r.sent_to, refused: r.refused })
        : t("system.attacks.testSent", { count: r.sent_to });
    });

  const email = view?.email;
  return (
    <div className="console-page">
      <div className="console-title">
        <h2>{t("system.attacks.title")}</h2>
        <span className="settings-muted">{t("system.attacks.subtitle")}</span>
      </div>
      <ErrorNotice error={err} />
      {note && <div className="settings-help" role="status">{note}</div>}
      <div className="console-pane">
        <div className="console-detail">
          <div className="console-detail-body">
            {!view ? (
              <p className="settings-muted">{err ? null : t("system.common.loading")}</p>
            ) : (
              <>
                <p className="settings-help">
                  {view.mode === "limits" ? t("system.attacks.modeLimits") : view.blocking ? t("system.attacks.modeBlock") : t("system.attacks.modeObserve")}
                </p>

                <div className="console-section-label">{t("system.attacks.alarms")}</div>
                {view.alarms.length === 0 ? (
                  <p className="settings-muted">{t("system.attacks.noAlarms")}</p>
                ) : (
                  <table className="settings-table">
                    <thead>
                      <tr>
                        <th>{t("system.attacks.col.time")}</th>
                        <th>{t("system.attacks.col.what")}</th>
                        <th>{t("system.attacks.col.target")}</th>
                        <th>{t("system.attacks.col.email")}</th>
                        <th>{t("system.attacks.col.seen")}</th>
                      </tr>
                    </thead>
                    <tbody>
                      {view.alarms.map((a: AuthGuardAlarm) => (
                        <tr key={a.id}>
                          <td>{when(a.created_at)}</td>
                          <td>
                            {KIND[a.kind] ? t(KIND[a.kind]) : a.kind}
                            {a.address && <> <code>{a.address}</code></>}
                          </td>
                          <td><code>{a.target}</code></td>
                          <td>{emailText(t, a.email)}</td>
                          <td>
                            {a.seen_at ? (
                              t("system.attacks.seenBy", { who: a.seen_by || "—", time: when(a.seen_at) })
                            ) : (
                              <button type="button" className="console-btn" disabled={busy}
                                onClick={() => void act(async () => { await markAuthAlarmSeen(a.id); return null; })}>
                                {t("system.attacks.seen")}
                              </button>
                            )}
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                )}

                <div className="console-section-label">{t("system.attacks.attacks")}</div>
                {view.attacks.length === 0 ? (
                  <p className="settings-muted">{t("system.attacks.noAttacks")}</p>
                ) : (
                  <>
                    <table className="settings-table">
                      <thead>
                        <tr>
                          <th>{t("system.attacks.col.started")}</th>
                          <th>{t("system.attacks.col.ended")}</th>
                          <th>{t("system.attacks.col.target")}</th>
                          <th>{t("system.attacks.col.interfaces")}</th>
                          <th>{t("system.attacks.col.addresses")}</th>
                          <th>{t("system.attacks.col.guesses")}</th>
                          <th>{t("system.attacks.col.wouldRefuse")}</th>
                          <th>{t("system.attacks.col.wouldRefuseRight")}</th>
                        </tr>
                      </thead>
                      <tbody>
                        {view.attacks.map((a) => (
                          <tr key={a.id}>
                            <td>{when(a.started_at)}</td>
                            <td>{a.running ? <strong>{t("system.attacks.running")}</strong> : when(a.ended_at)}</td>
                            <td><code>{a.target}</code></td>
                            <td>{a.surfaces.join(", ")}</td>
                            <td>{fmt.number(a.sources)}</td>
                            <td>{fmt.number(a.guesses)}</td>
                            <td>{fmt.number(a.would_refuse)}</td>
                            <td>{fmt.number(a.would_refuse_right)}</td>
                          </tr>
                        ))}
                      </tbody>
                    </table>
                    <p className="settings-help">{t("system.attacks.wouldRefuseHelp")}</p>
                  </>
                )}

                <div className="console-section-label">{t("system.attacks.caught")}</div>
                {view.caught.length === 0 ? (
                  <p className="settings-muted">{t("system.attacks.noCaught")}</p>
                ) : (
                  <table className="settings-table">
                    <thead>
                      <tr>
                        <th>{t("system.attacks.col.address")}</th>
                        <th>{t("system.attacks.col.time")}</th>
                        <th>{t("system.attacks.col.until")}</th>
                        <th>{t("system.attacks.col.target")}</th>
                        <th>{t("system.attacks.col.credentials")}</th>
                        <th />
                      </tr>
                    </thead>
                    <tbody>
                      {view.caught.map((c) => (
                        <tr key={c.id}>
                          <td>{c.address ? <code>{c.address}</code> : t("system.attacks.addressUnknown")}</td>
                          <td>{when(c.caught_at)}</td>
                          <td>{when(c.caught_until)}</td>
                          <td><code>{c.target}</code></td>
                          <td>{fmt.number(c.credentials)}</td>
                          <td>
                            <button type="button" className="console-btn" disabled={busy} onClick={() => release(c.id, c.address)}>
                              {t("system.attacks.release")}
                            </button>
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                )}

                <div className="console-section-label">{t("system.attacks.email")}</div>
                {!email ? (
                  <p className="settings-help">
                    {t.rich("system.attacks.emailOff", { key: <code>{/* i18n-allow: config key */}auth.guard.alarm.email</code> })}
                  </p>
                ) : (
                  <>
                    <MetaGrid
                      rows={[
                        [t("system.attacks.emailServer"), <code key="s">{`${email.host}:${email.port} (${email.tls})`}</code>],
                        [t("system.attacks.emailUser"), email.username ? <code key="u">{email.username}</code> : null],
                        [
                          t("system.attacks.emailPassword"),
                          email.password_env ? (
                            <span key="p">
                              <code>{email.password_env}</code>{" "}
                              {email.password_set ? t("system.attacks.passwordSet") : <strong>{t("system.attacks.passwordUnset")}</strong>}
                            </span>
                          ) : null,
                        ],
                        [t("system.attacks.emailFrom"), email.from],
                        [t("system.attacks.emailTo"), email.to.join(", ")],
                        [
                          t("system.attacks.emailLast"),
                          email.last ? `${when(email.last.at)}, ${emailText(t, email.last)}` : t("system.attacks.emailNever"),
                        ],
                      ]}
                    />
                    <button type="button" className="console-btn" disabled={busy} onClick={test}>
                      {t("system.attacks.test")}
                    </button>
                  </>
                )}

                <p className="settings-help">
                  {t.rich("system.attacks.auditHelp", { path: <code>{/* i18n-allow: API route */}GET /v1/_audit</code> })}
                </p>
              </>
            )}
          </div>
        </div>
      </div>
    </div>
  );
}
