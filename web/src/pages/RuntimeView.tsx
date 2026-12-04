import { useEffect, useState } from "react";
import { Link } from "react-router-dom";
import { getRuntimeState, pauseRuntime, resumeRuntime, type RuntimeStateResponse } from "../api";
import { DetailHeader, MetaGrid } from "../components/console/parts";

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

export function lastActionText(a: LastAction): string {
  const time = a.at.toLocaleTimeString();
  if (a.kind === "resumed") return `resumed at ${time}, ${a.runs} run${a.runs === 1 ? "" : "s"} released`;
  const parts = [`paused at ${time}`, `in ${a.durationMs ?? 0} ms`, `${a.runs} run${a.runs === 1 ? "" : "s"} parked`];
  if (a.forceCancelled) parts.push(`${a.forceCancelled} cancelled at the timeout`);
  return parts.join(", ");
}

const STATE_TEXT: Record<RuntimeStateResponse["state"], string> = {
  running: "new runs are admitted",
  pausing: "in-flight runs are parking; new runs return 503",
  paused: "new runs return 503 until resumed",
};

const errText = (e: unknown) => (e instanceof Error ? e.message : String(e));

export default function RuntimeView() {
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
    const t = setInterval(refresh, POLL_MS);
    return () => clearInterval(t);
  }, []);

  const doPause = async () => {
    if (busy) return;
    if (
      !confirm(
        "Pause the runtime? Each in-flight run finishes the call it is in and parks at its next step; nothing is cancelled. New runs return 503 until you resume.",
      )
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
        <h2>Runtime</h2>
        <span className="settings-muted">quiesce for a maintenance window or a consistent snapshot</span>
      </div>
      {err && <div className="settings-error">{err}</div>}
      <div className="console-pane">
        <div className="console-detail">
          <DetailHeader
            crumbs={[{ label: "Runtime" }]}
            actions={
              unavailable ? undefined : (
                <>
                  <button
                    type="button"
                    className="console-btn"
                    disabled={busy || !running}
                    onClick={() => void doPause()}
                    title="Stop admitting runs and park the in-flight ones"
                  >
                    Pause
                  </button>
                  <button
                    type="button"
                    className="console-btn console-primary"
                    disabled={busy || !state || running}
                    onClick={() => void doResume()}
                    title="Admit runs again and release the parked ones"
                  >
                    Resume
                  </button>
                </>
              )
            }
          />
          <div className="console-detail-body">
            {unavailable ? (
              <p className="settings-muted">Pause and resume are not wired on this instance.</p>
            ) : (
              <>
                <MetaGrid
                  rows={[
                    [
                      "state",
                      state ? (
                        <span key="s">
                          <span className={`runtime-state runtime-state-${state.state}`}>{state.state}</span>{" "}
                          <span className="settings-muted">{STATE_TEXT[state.state]}</span>
                        </span>
                      ) : (
                        "…"
                      ),
                    ],
                    ["paused runs", state ? String(state.paused_runs_count) : null],
                    ["last action", last ? lastActionText(last) : null],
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
            <div className="console-section-label">what pause does</div>
            <p className="settings-help">
              Pausing stops admitting runs: a new run, from any surface, returns 503 until the runtime is resumed. Each
              in-flight run finishes the call it is in and parks at its next step; nothing is cancelled. Resume releases
              the parked runs where they stopped. Pause before capturing a snapshot, so no run changes the state under
              it; the same pause and resume are in the top bar and the <code>loomcycle pause</code> /{" "}
              <code>resume</code> CLI.
            </p>
            <div className="console-section-label">related</div>
            <p className="settings-help">
              <Link to="/snapshots">Snapshots →</Link> capture and restore the runtime&rsquo;s state.{" "}
              <Link to="/audit">Audit →</Link> token mints, restores and the other admin actions.
            </p>
          </div>
        </div>
      </div>
    </div>
  );
}
