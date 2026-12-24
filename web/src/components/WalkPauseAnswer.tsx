import { useState } from "react";
import { type InterruptAction, type WalkPause } from "../api";
import { useAgentsT } from "../i18n/agents";
import { ConfirmButton } from "./ConfirmButton";

// WalkPauseAnswer shows what a paused team walk is waiting on and the answers
// it takes, from the interrupt's walk_pause. The prompts are untrusted text (a
// channel message, another agent's answer): they are only ever drawn as text.
export function WalkPauseAnswer({
  pause,
  onAnswer,
}: {
  pause: WalkPause;
  onAnswer: (action: InterruptAction) => Promise<void>;
}) {
  const t = useAgentsT();
  const pending = pause.pending ?? 0;
  const targets = pause.reroute_to ?? [];
  const [n, setN] = useState("1");
  const [target, setTarget] = useState(targets[0] ?? "");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const answer = async (a: InterruptAction) => {
    setBusy(true);
    setErr(null);
    try {
      await onAnswer(a);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  const count = Number(n);
  const countOk = Number.isInteger(count) && count >= 1 && count <= pending;
  const offers = (a: InterruptAction["action"]) => pause.answers.includes(a);
  const state = <code>{pause.state}</code>;
  return (
    <div className="walk-pause-answer">
      <p>
        {pause.type === "iteration_cap"
          ? t.rich("agents.walk.pausedAtCap", { state, count: pause.count ?? 0, max: pause.max_iterations ?? 0 })
          : pause.type === "transition_cap"
          ? t.rich("agents.walk.pausedAtTakes", { state, to: <code>{pause.to}</code>, on: <code>{pause.transition}</code>, max: pause.max_takes ?? 0 })
          : t.rich("agents.walk.pausedBefore", { state, pending, size: pause.wave_size ?? 0 })}
      </p>
      {pause.prompts?.map((p) => (
        <div key={p.index} className="walk-pause-prompt">
          <div className="team-walk-muted">
            [{p.index}] <code>{p.agent}</code>
            {p.truncated && <> · {t("agents.walk.promptCut")}</>}
          </div>
          {p.message && <pre className="team-walk-question">{p.message}</pre>}
        </div>
      ))}
      <div className="team-walk-buttons">
        <button type="button" className="resume-btn" disabled={busy} onClick={() => void answer({ action: "continue" })}>
          {pause.type === "iteration_cap"
            ? t("agents.walk.continueCap")
            : pause.type === "transition_cap"
            ? t("agents.walk.continueTakes")
            : t("agents.walk.continue", { pending })}
        </button>
        {offers("release") && (
          <>
            <input
              type="number"
              min={1}
              max={Math.max(1, pending)}
              value={n}
              onChange={(e) => setN(e.target.value)}
              disabled={busy}
              aria-label={t("agents.walk.releaseAria")}
              className="team-walk-n"
            />
            <button type="button" disabled={busy || !countOk} onClick={() => void answer({ action: "release", count })}>
              {t("agents.walk.release", { n: countOk ? count : "n" })}
            </button>
          </>
        )}
        {offers("reroute") && targets.length > 0 && (
          <>
            <select
              value={target}
              onChange={(e) => setTarget(e.target.value)}
              disabled={busy}
              aria-label={t("agents.walk.rerouteAria")}
            >
              {targets.map((s) => (
                <option key={s} value={s}>
                  {s}
                </option>
              ))}
            </select>
            <button type="button" disabled={busy} onClick={() => void answer({ action: "reroute", state: target })}>
              {t("agents.walk.reroute")}
            </button>
          </>
        )}
        <ConfirmButton
          label={t("agents.walk.abort")}
          confirmLabel={t("agents.walk.confirmAbort")}
          keepLabel={t("agents.walk.keepPaused")}
          onConfirm={() => answer({ action: "abort" })}
          disabled={busy}
        />
      </div>
      {err && <div className="err">{err}</div>}
    </div>
  );
}
