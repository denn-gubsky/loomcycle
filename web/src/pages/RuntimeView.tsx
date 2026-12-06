import { useEffect, useState } from "react";
import { Link } from "react-router-dom";
import { getRuntimeState, pauseRuntime, resumeRuntime, type RuntimeStateResponse } from "../api";
import { DetailHeader, MetaGrid } from "../components/console/parts";
import { useFormat, type Formatters } from "@loomcycle/i18n";
import { englishFormat, englishSystemT, useSystemT, type SystemT } from "../i18n/system";

// RuntimeView (/runtime) pauses and resumes the runtime (the `pause` / `resume`
// CLI), in the console frame of the other pages. There is nothing to list, so it
// is one detail pane: the state and the paused runs, the last pause or resume
// this page made, and what pausing does.
const POLL_MS = 5_000;

// The last pause or resume made from this page, with what the server reported.
export interface LastAction {
  kind: "paused" | "resumed";
  at: Date;
  runs: number;
  durationMs?: number;
  forceCancelled?: number;
  warnings?: string[];
}

export function lastActionText(a: LastAction, t: SystemT = englishSystemT, fmt: Formatters = englishFormat): string {
  const time = fmt.time(a.at, true);
  if (a.kind === "resumed") return t("system.runtime.last.resumed", { time, count: a.runs });
  const parts = [
    t("system.runtime.last.pausedAt", { time }),
    t("system.runtime.last.took", { duration: a.durationMs ?? 0 }),
    t("system.runtime.last.parked", { count: a.runs }),
  ];
  if (a.forceCancelled) parts.push(t("system.runtime.last.forceCancelled", { count: a.forceCancelled }));
  return parts.join(", ");
}

const STATE_TEXT = {
  running: "system.runtime.stateText.running",
  pausing: "system.runtime.stateText.pausing",
  paused: "system.runtime.stateText.paused",
} as const satisfies Record<RuntimeStateResponse["state"], string>;

const STATE_LABEL = {
  running: "system.runtime.state.running",
  pausing: "system.runtime.state.pausing",
  paused: "system.runtime.state.paused",
} as const satisfies Record<RuntimeStateResponse["state"], string>;

const errText = (e: unknown) => (e instanceof Error ? e.message : String(e));

export default function RuntimeView() {
  const t = useSystemT();
  const fmt = useFormat();
  const [state, setState] = useState<RuntimeStateResponse | null>(null);
  const [unavailable, setUnavailable] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [last, setLast] = useState<LastAction | null>(null);

  const refresh = async () => {
    try {
      setState(await getRuntimeState());
      setUnavailable(false);
      setErr(null);
    } catch (e) {
      const msg = errText(e);
      // 503: this server has no pause manager wired.
      if (msg.includes("503")) setUnavailable(true);
      else setErr(msg);
    }
  };

  useEffect(() => {
    void refresh();
    const timer = setInterval(refresh, POLL_MS);
    return () => clearInterval(timer);
  }, []);

  const doPause = async () => {
    if (busy) return;
    if (
      !confirm(t("system.runtime.confirmPause"))
    )
      return;
    setBusy(true);
    try {
      const r = await pauseRuntime();
      setState({ state: r.state as RuntimeStateResponse["state"], paused_runs_count: r.paused_runs_count });
      setLast({
        kind: "paused",
        at: new Date(),
        runs: r.paused_runs_count,
        durationMs: r.duration_ms,
        forceCancelled: r.force_cancelled_count,
        warnings: r.warnings,
      });
      setErr(null);
    } catch (e) {
      setErr(errText(e));
    } finally {
      setBusy(false);
    }
  };

  const doResume = async () => {
    if (busy) return;
    setBusy(true);
    try {
      const r = await resumeRuntime();
      setState({ state: r.state as RuntimeStateResponse["state"], paused_runs_count: 0 });
      setLast({ kind: "resumed", at: new Date(), runs: r.resumed_runs_count, warnings: r.warnings });
      setErr(null);
    } catch (e) {
      setErr(errText(e));
    } finally {
      setBusy(false);
    }
  };

  const running = state?.state === "running";

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>{t("system.runtime.title")}</h2>
        <span className="settings-muted">{t("system.runtime.subtitle")}</span>
      </div>
      {err && <div className="settings-error">{err}</div>}
      <div className="console-pane">
        <div className="console-detail">
          <DetailHeader
            crumbs={[{ label: t("system.runtime.title") }]}
            actions={
              unavailable ? undefined : (
                <>
                  <button
                    type="button"
                    className="console-btn"
                    disabled={busy || !running}
                    onClick={() => void doPause()}
                    title={t("system.runtime.pauseTitle")}
                  >
                    {t("system.runtime.pause")}
                  </button>
                  <button
                    type="button"
                    className="console-btn console-primary"
                    disabled={busy || !state || running}
                    onClick={() => void doResume()}
                    title={t("system.runtime.resumeTitle")}
                  >
                    {t("system.runtime.resume")}
                  </button>
                </>
              )
            }
          />
          <div className="console-detail-body">
            {unavailable ? (
              <p className="settings-muted">{t("system.runtime.unavailable")}</p>
            ) : (
              <>
                <MetaGrid
                  rows={[
                    [
                      t("system.runtime.meta.state"),
                      state ? (
                        <span key="s">
                          <span className={`runtime-state runtime-state-${state.state}`}>
                            {STATE_LABEL[state.state] ? t(STATE_LABEL[state.state]) : state.state}
                          </span>{" "}
                          <span className="settings-muted">{STATE_TEXT[state.state] ? t(STATE_TEXT[state.state]) : null}</span>
                        </span>
                      ) : (
                        "…"
                      ),
                    ],
                    [t("system.runtime.meta.pausedRuns"), state ? fmt.number(state.paused_runs_count) : null],
                    [t("system.runtime.meta.lastAction"), last ? lastActionText(last, t, fmt) : null],
                  ]}
                />
                {last?.warnings && last.warnings.length > 0 && (
                  <div className="settings-warning">
                    <ul className="restore-warnings">
                      {last.warnings.map((w, i) => (
                        <li key={i}>{w}</li>
                      ))}
                    </ul>
                  </div>
                )}
              </>
            )}
            <div className="console-section-label">{t("system.runtime.aboutLabel")}</div>
            <p className="settings-help">
              {t.rich("system.runtime.about", { pause: <code>{/* i18n-allow: CLI command */}loomcycle pause</code>, resume: <code>{/* i18n-allow: CLI command */}resume</code> })}
            </p>
            <div className="console-section-label">{t("system.common.related")}</div>
            <p className="settings-help">
              {t.rich("system.runtime.related.snapshots", {
                link: <Link to="/snapshots">{t("system.runtime.related.snapshotsLink")}</Link>,
              })}{" "}
              {t.rich("system.runtime.related.audit", { link: <Link to="/audit">{t("system.runtime.related.auditLink")}</Link> })}
            </p>
          </div>
        </div>
      </div>
    </div>
  );
}
