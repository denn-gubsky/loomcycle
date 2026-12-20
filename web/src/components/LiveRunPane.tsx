import { useEffect, useMemo, useRef, useState } from "react";
import { OptionMark, optionMarkProps } from "./OptionMark";
import TerminalTranscript from "./TerminalTranscript";
import {
  type LiveUsage,
  type PendingInterrupt,
  type RunStatus,
} from "../hooks/useRunStream";
import { OTHER_ANSWER_MAX_CHARS, type TranscriptEvent } from "../api";
import { settledToolIds } from "../lib/toolSettlement";
import { metricsFromEvents } from "../lib/runMetrics";
import RunMetricsBar from "./RunMetricsBar";
import AclRemovedNotice from "./AclRemovedNotice";
import ContextMethodBadge, { useRunContextMethod } from "./ContextMethodBadge";
import { priorityText, statusText, useRunsT } from "../i18n/runs";

// LiveRunPane renders one run's live transcript + controls. Decoupled
// from useRunStream (takes plain props) so both the single-run tab and
// each ensemble cell can render it. Shows a status pill, the streamed
// transcript via the shared TerminalTranscript, a Cancel button while
// running, an inline Interruption prompt (Claude-Code-style) when the agent
// asks a question, and an always-on terminal prompt: while the run is live it
// STEERS the agent mid-flight (or resumes a parked interactive run); between
// turns it CONTINUES the session. (`onContinue` is the legacy between-turns-
// only fallback for ensemble cells that don't pass `onSend`.)
export default function LiveRunPane({
  events,
  status,
  agentId,
  sessionId,
  runId,
  error,
  onCancel,
  onContinue,
  onSend,
  onCompact,
  awaitingInput,
  lastUsage,
  pendingInterrupt,
  onAnswerInterrupt,
  compact,
  contextWindow,
}: {
  events: TranscriptEvent[];
  status: RunStatus;
  agentId: string;
  sessionId: string;
  runId?: string;
  error: string | null;
  onCancel: () => void;
  onContinue?: (prompt: string) => void;
  onSend?: (text: string) => void;
  onCompact?: () => void;
  awaitingInput?: boolean;
  lastUsage?: LiveUsage | null;
  pendingInterrupt?: PendingInterrupt | null;
  onAnswerInterrupt?: (answer: string) => void;
  compact?: boolean;
  // The window a run of this agent starts with, when the caller knows it
  // before the first model call reports one (see RunMetricsBar).
  contextWindow?: number;
}) {
  const t = useRunsT();
  const [followUp, setFollowUp] = useState("");
  const taRef = useRef<HTMLTextAreaElement>(null);
  // Auto-grow the input with its content (up to a cap), and shrink back to one
  // line after a send clears it.
  useEffect(() => {
    const ta = taRef.current;
    if (!ta) return;
    ta.style.height = "auto";
    ta.style.height = `${Math.min(ta.scrollHeight, 160)}px`;
  }, [followUp]);

  const running = status === "running";
  // The terminal prompt is available once a run exists (so steering works as
  // soon as the run_id is known), hidden while an interruption is pending
  // (that prompt takes precedence) and before any run starts.
  const promptHandler = onSend ?? onContinue;
  const showPrompt =
    !!promptHandler && !pendingInterrupt && status !== "idle" && !!(sessionId || runId);
  // The legacy onContinue can only fire between turns; onSend handles both.
  const promptDisabled = !onSend && running;

  const doSend = () => {
    if (!promptHandler || !followUp.trim() || promptDisabled) return;
    promptHandler(followUp.trim());
    setFollowUp("");
  };
  const handleSend = (e: React.FormEvent) => {
    e.preventDefault();
    doSend();
  };
  // Enter sends; Shift+Enter inserts a soft newline (multi-line editing).
  const onKeyDown = (e: React.KeyboardEvent<HTMLTextAreaElement>) => {
    if (e.key === "Enter" && !e.shiftKey) {
      e.preventDefault();
      doSend();
    }
  };

  // Composer chrome from REAL run data: the model the run is actually being
  // served by (latest usage event) and how many distinct MCP servers it has
  // reached so far (derived from mcp__<server>__<tool> tool_call names in the
  // transcript). Both populate as the run produces events; absent → omitted.
  const model = lastUsage?.model ?? "";
  const mcpCount = useMemo(() => {
    const servers = new Set<string>();
    for (const e of events) {
      const name = e.event?.tool_use?.name;
      if (name && name.startsWith("mcp__")) {
        const server = name.split("__")[1];
        if (server) servers.add(server);
      }
    }
    return servers.size;
  }, [events]);

  // The metrics bar's numbers, from the usage frames on the stream (one per
  // model call; a re-attach replays them, so a returning operator sees the
  // same totals).
  const metrics = useMemo(() => metricsFromEvents(events), [events]);
  // What the run does with its context as the window fills, beside Compact.
  const contextMethod = useRunContextMethod(runId);

  // The agent is actively working when the run is live, not parked awaiting
  // input, and not blocked on an interruption — i.e. a provider call is in
  // flight, the model is streaming, or a tool is executing. That's when the
  // flashing indicator shows. The label adapts: a tool_call with no matching
  // tool_result yet means a tool is running; otherwise we're waiting on the
  // model (request in flight / response streaming in).
  const busy = running && !awaitingInput && !pendingInterrupt;
  const busyHint = useMemo(() => {
    const resultIds = settledToolIds(events);
    for (let i = events.length - 1; i >= 0; i--) {
      const tu = events[i].event?.tool_use;
      if (tu?.id && !resultIds.has(tu.id)) return t("runs.live.busyTool", { tool: tu.name ?? "" });
    }
    return t("runs.live.busyModel");
  }, [events, t]);

  return (
    <div className={compact ? "live-run-pane live-run-pane-compact" : "live-run-pane"}>
      <div className="live-run-header">
        <span className={`pill ${status}`}>{statusText(t, status)}</span>
        {agentId && <code className="live-run-agentid">{agentId}</code>}
        <ContextMethodBadge method={contextMethod} />
        {onCompact &&
          !pendingInterrupt &&
          events.length > 0 &&
          (status === "running" || status === "completed") && (
            <button
              type="button"
              className="live-run-compact"
              onClick={onCompact}
              disabled={
                !(status === "completed" || (status === "running" && !!awaitingInput))
              }
              title={
                status === "running" && !awaitingInput
                  ? t("runs.live.compact.wait")
                  : t("runs.live.compact.title")
              }
            >
              {t("runs.live.compact")}
            </button>
          )}
        {status === "running" && (
          <button
            type="button"
            className="live-run-cancel"
            onClick={onCancel}
            title={t("runs.live.stop.title")}
          >
            <span aria-hidden="true">✕</span> {t("runs.live.stop")}
          </button>
        )}
      </div>

      <RunMetricsBar metrics={metrics} running={running} knownWindow={contextWindow} />

      {error && <div className="error-banner">{error}</div>}

      <AclRemovedNotice events={events} />

      {events.length === 0 && status === "idle" ? (
        <div className="empty-state">{t("runs.live.noRun")}</div>
      ) : (
        <TerminalTranscript events={events} t={t} />
      )}

      {/* Inline interruption prompt — the agent is blocked on a question; the
          same SSE stream resumes once it's answered. Takes precedence over the
          continue box (which only shows between turns). */}
      {pendingInterrupt && onAnswerInterrupt && (
        <InterruptPrompt pending={pendingInterrupt} onAnswer={onAnswerInterrupt} />
      )}

      {awaitingInput && running && (
        <div className="live-run-awaiting">{t("runs.live.awaiting")}</div>
      )}

      {busy && (
        <div className="live-run-busy" aria-live="polite">
          <span className="live-run-busy-dot" aria-hidden="true" />
          {busyHint}
        </div>
      )}

      {showPrompt && (
        <form className="composer" onSubmit={handleSend}>
          <textarea
            ref={taRef}
            className="composer-input"
            value={followUp}
            onChange={(e) => setFollowUp(e.target.value)}
            onKeyDown={onKeyDown}
            disabled={promptDisabled}
            rows={1}
            placeholder={
              promptDisabled
                ? t("runs.live.placeholder.wait")
                : running
                  ? awaitingInput
                    ? t("runs.live.placeholder.resume")
                    : t("runs.live.placeholder.steer")
                  : t("runs.live.placeholder.continue")
            }
          />
          <div className="composer-footer">
            <div className="composer-meta">
              {model && (
                <span className="composer-model" title={t("runs.live.model.title", { model })}>
                  <span aria-hidden="true">⚙</span> {model}
                </span>
              )}
              {mcpCount > 0 && (
                <span className="composer-mcp" title={t("runs.live.mcp.title", { count: mcpCount })}>
                  {t("runs.live.mcp", { count: mcpCount })}
                </span>
              )}
            </div>
            <button
              type="submit"
              className="composer-send"
              disabled={!followUp.trim() || promptDisabled}
              aria-label={t("runs.live.send")}
              title={t("runs.live.send.title")}
            >
              ↑
            </button>
          </div>
        </form>
      )}
    </div>
  );
}

// InterruptPrompt renders the agent's pending question inline: a button per
// option when the ask declared a fixed set, else a free-text answer box.
function InterruptPrompt({
  pending,
  onAnswer,
}: {
  pending: PendingInterrupt;
  onAnswer: (answer: string) => void;
}) {
  const t = useRunsT();
  const [text, setText] = useState("");
  const hasOptions = pending.options && pending.options.length > 0;

  const submit = (e: React.FormEvent) => {
    e.preventDefault();
    if (!text.trim()) return;
    onAnswer(text.trim());
    setText("");
  };

  return (
    <div className="live-run-interrupt">
      <div className="live-run-interrupt-q">
        <span className="live-run-interrupt-badge">{t("runs.live.interruption")}</span>
        {pending.priority && pending.priority !== "normal" && (
          <span className={`live-run-interrupt-prio prio-${pending.priority}`}>
            {priorityText(t, pending.priority)}
          </span>
        )}
        <span>{pending.question || t("runs.live.waitingForInput")}</span>
      </div>
      {pending.context && (
        <div className="live-run-interrupt-context">{pending.context}</div>
      )}
      {hasOptions && (
        <div className="live-run-interrupt-options">
          {pending.options!.map((opt) => {
            const mark = optionMarkProps(t, pending.recommended, opt);
            return (
              <button
                key={opt}
                type="button"
                className={"live-run-interrupt-option" + mark.className}
                title={mark.title}
                onClick={() => onAnswer(opt)}
              >
                {opt}
                <OptionMark levels={pending.recommended} option={opt} />
              </button>
            );
          })}
        </div>
      )}
      {/* RFC HG: a question with options that allows other answers also
          takes the person's own, beside the option buttons. */}
      {(!hasOptions || pending.allowOther) && (
        <form className="live-run-interrupt-form" onSubmit={submit}>
          <input
            type="text"
            value={text}
            onChange={(e) => setText(e.target.value)}
            placeholder={hasOptions ? t("runs.answer.otherPlaceholder") : t("runs.answer.placeholder")}
            aria-label={hasOptions ? t("runs.answer.other") : undefined}
            maxLength={hasOptions ? OTHER_ANSWER_MAX_CHARS : undefined}
            autoFocus={!hasOptions}
          />
          <button type="submit" disabled={!text.trim()}>
            {t("runs.live.answer")}
          </button>
        </form>
      )}
    </div>
  );
}
