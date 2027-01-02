import { useEffect, useMemo, useRef, useState, type MouseEvent as ReactMouseEvent, type ReactNode } from "react";
import { Link } from "react-router-dom";
import {
  Agent,
  EventPayload,
  SystemPromptPayload,
  TranscriptEvent,
  cancelAgent,
  cancelResidentChildTurn,
  cancelRun,
  closeResidentChild,
  getAgent,
  getRun,
  getTranscript,
} from "../api";
import Breadcrumbs, { type BreadcrumbAncestor } from "./Breadcrumbs";
import DraftPanel from "./DraftPanel";
import { withoutVoidedAttempts } from "../lib/attempts";
import { appCallGroupLine, appCallsOf, groupAppCalls } from "../lib/appCall";
import { fileCapturedLine } from "../lib/fileCaptured";
import { InboxDownloadButton } from "./InboxDownloadButton";
import { VolumeDownloadButton } from "./VolumeDownloadButton";
import { fileStoredLine, volumeDownloadPath } from "../lib/fileStored";
import { englishRunsT, useRunsT, type RunsT } from "../i18n/runs";
import { transcriptionLine } from "../lib/transcription";
import { settledToolIds } from "../lib/toolSettlement";
import { promptSegments } from "../lib/transcriptPayload";
import { metricsFromEvents } from "../lib/runMetrics";
import { ContextMeter, RunRate } from "./RunMetricsBar";
import { RunContextMethod } from "./ContextMethodBadge";
import {
  awaitedChildrenOf,
  isTeamWalkAgentId,
  parentRunHref,
  runClockOf,
  runRowHref,
  runTeamOf,
  shortDuration,
  type RunSelection,
} from "../lib/runLineage";
import TerminalTranscript from "./TerminalTranscript";
import { useTraceURLTemplate } from "./Layout";
import { traceURL } from "../lib/traceLink";
import ViewToggle, { useViewMode } from "./ViewToggle";
import {
  type AgentTab,
  AgentTabStrip,
  ChannelsTab,
  InterruptsTab,
  MemoryTab,
  useAgentTab,
} from "./AgentDetailTabs";
import { useFormat, type Formatters } from "@loomcycle/i18n";
import { useAgentsT, useDuration, type AgentsT } from "../i18n/agents";

// AgentDetailPane renders one agent's status header + the
// scrollable event-card stream. Takes agentId as a prop so it can
// live inside the new split-view layout (commit 5) OR be wrapped by
// a standalone page that reads useParams (current AgentDetail.tsx
// shell).
//
// Extracted from pages/AgentDetail.tsx in commit 2 of the v0.8.20
// Web UI refactor — pure refactor with byte-identical render.

// Auto-refresh cadence for live runs. Static runs (completed /
// failed / cancelled) skip polling.
const REFRESH_MS = 1_500;

export interface AgentDetailPaneProps {
  // runId names the run to show. agentId is for a selection with no
  // run id; the server resolves it to one of that agent's runs.
  agentId?: string;
  runId?: string;
  // Optional ancestors chain — used by the split-view parent
  // (commit 5+) to feed the full hierarchy without per-pane
  // re-fetching. When omitted, the pane derives a single-level
  // ancestor (the parent_agent_id of the loaded agent, if any)
  // from a one-shot fetch — enough for the standalone
  // /agents/:agentId deep-link route.
  ancestors?: BreadcrumbAncestor[];
  // Optional select callback — used by the split-view parent to
  // re-target the right pane on breadcrumb click. When omitted,
  // breadcrumbs fall back to <Link to=/agents/:id/>.
  onSelect?: (sel: RunSelection) => void;
}

// A team walk files its run under the team's agent id, which agent-scoped
// memory and channel cursors are not kept for.
const WALK_HIDDEN_TABS: readonly AgentTab[] = ["memory", "channels"];

// RunTraceLink opens the run's trace in the operator's tracing UI, when the
// server names one (LOOMCYCLE_TRACE_URL_TEMPLATE) and the run was traced.
export function RunTraceLink({ run }: { run: Pick<Agent, "trace_id"> }) {
  const t = useAgentsT();
  const href = traceURL(useTraceURLTemplate(), run.trace_id);
  if (!href) return null;
  return (
    <span>
      <a href={href} target="_blank" rel="noopener noreferrer" title={t("agents.detail.traceTitle")}>
        {t("agents.detail.openTrace")}
      </a>
    </span>
  );
}

// stopRun is the header's cancel. A team walk is stopped by its run id: its
// agent id is shared by every walk of the team and the agent cancel route
// rejects it. Every other run keeps whole-run cancel by agent id, since the
// run-id route only stops the current turn of an interactive run.
export function stopRun(run: Pick<Agent, "agent_id" | "run_id">, reason: string): Promise<unknown> {
  if (isTeamWalkAgentId(run.agent_id)) {
    if (!run.run_id) return Promise.reject(new Error("this team walk has no run id to cancel"));
    return cancelRun(run.run_id, reason);
  }
  return cancelAgent(run.agent_id, reason);
}

export default function AgentDetailPane(props: AgentDetailPaneProps) {
  const { agentId, runId } = props;
  // A team walk id alone names no run (every walk of the team shares it) and
  // GET /v1/agents/{id} rejects it, so ask for one walk instead of reading it.
  if (!runId && isTeamWalkAgentId(agentId)) return <TeamWalkOnly agentId={agentId ?? ""} />;
  // Keyed on the selection: a new selection mounts fresh state, so the
  // previous run's header, transcript and error never show under the new one,
  // and the previous run's poll stops with its unmount.
  return <AgentDetailPaneBody key={runId ? `run:${runId}` : `agent:${agentId ?? ""}`} {...props} />;
}

function TeamWalkOnly({ agentId }: { agentId: string }) {
  const t = useAgentsT();
  return (
    <div className="agent-detail">
      <div className="empty">{t.rich("agents.detail.teamWalkOnly", { id: <code>{agentId}</code> })}</div>
    </div>
  );
}

function AgentDetailPaneBody({ agentId, runId, ancestors, onSelect }: AgentDetailPaneProps) {
  const t = useAgentsT();
  const f = useFormat();
  const duration = useDuration();
  const [agent, setAgent] = useState<Agent | null>(null);
  const [events, setEvents] = useState<TranscriptEvent[]>([]);
  const [err, setErr] = useState<string | null>(null);
  const [cancelInFlight, setCancelInFlight] = useState(false);
  const [residentInFlight, setResidentInFlight] = useState(false); // RFC BK P3
  const [parentAgent, setParentAgent] = useState<Agent | null>(null);
  // A draft discarded from this pane no longer exists: say so instead of
  // showing (or re-fetching into an error) the run that was just deleted.
  const [discarded, setDiscarded] = useState(false);
  const tailRef = useRef<HTMLDivElement | null>(null);

  // Initial fetch + auto-refresh while running.
  useEffect(() => {
    const read = runId ? () => getRun(runId) : agentId ? () => getAgent(agentId) : undefined;
    if (!read) return;
    let cancelled = false;
    let timer: number | undefined;

    const fetchOnce = async () => {
      try {
        const a = await read();
        if (cancelled) return;
        setAgent(a);
        if (a.session_id) {
          const t = await getTranscript(a.session_id);
          if (!cancelled) setEvents(t.events ?? []);
        }
        setErr(null);
      } catch (e) {
        if (!cancelled) setErr(e instanceof Error ? e.message : String(e));
      } finally {
        if (!cancelled) {
          if (agent?.status === "running" || agent === null) {
            timer = window.setTimeout(fetchOnce, REFRESH_MS);
          }
        }
      }
    };
    fetchOnce();
    return () => {
      cancelled = true;
      if (timer !== undefined) window.clearTimeout(timer);
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [agentId, runId, agent?.status]);

  // Auto-scroll to the bottom on new events while running.
  useEffect(() => {
    if (agent?.status === "running" && tailRef.current) {
      tailRef.current.scrollIntoView({ behavior: "smooth", block: "end" });
    }
  }, [events.length, agent?.status]);

  // Fetch the immediate parent for the breadcrumb when no
  // ancestors prop is supplied. One-level only — for full
  // multi-level ancestry the split-view parent passes `ancestors`
  // and skips this branch. The parent is read by parent_run_id where
  // the row has one: the parent agent id resolves to one of that
  // agent's runs, not necessarily the one that spawned this run.
  useEffect(() => {
    if (ancestors !== undefined) return;
    // A walk parent with no run id names no one run, and the agent read
    // rejects its id.
    if (!agent?.parent_agent_id || (!agent.parent_run_id && isTeamWalkAgentId(agent.parent_agent_id))) {
      setParentAgent(null);
      return;
    }
    let cancelled = false;
    (agent.parent_run_id ? getRun(agent.parent_run_id) : getAgent(agent.parent_agent_id))
      .then((p) => { if (!cancelled) setParentAgent(p); })
      .catch(() => { if (!cancelled) setParentAgent(null); });
    return () => { cancelled = true; };
  }, [ancestors, agent?.parent_run_id, agent?.parent_agent_id]);

  // Resolve which ancestors to render. Either the prop the parent
  // supplied (split-view), or the one-shot parentAgent fetch
  // above (standalone deep link).
  const resolvedAncestors: BreadcrumbAncestor[] = useMemo(() => {
    if (ancestors !== undefined) return ancestors;
    if (!agent?.parent_agent_id) return [];
    if (parentAgent) {
      return [{
        agent_id: parentAgent.agent_id,
        run_id: parentAgent.run_id || undefined,
        agent: parentAgent.agent,
        status: parentAgent.status,
        inResultSet: true,
      }];
    }
    // Parent id known but row not yet loaded — render the slug
    // dimmed so the user still sees the hierarchy depth.
    return [{ agent_id: agent.parent_agent_id, run_id: agent.parent_run_id, inResultSet: false }];
  }, [ancestors, agent?.parent_agent_id, agent?.parent_run_id, parentAgent]);

  const renderedEvents = useMemo(() => groupAppCalls(coalesceText(withoutVoidedAttempts(events).filter(visible))), [events]);
  const awaited = useMemo(() => deriveAwaitedState(events), [events]);
  const [viewMode, setViewMode] = useViewMode();
  // v0.9.x — sub-tab strip above the transcript. Default "transcript"
  // shows the existing event-card stream + view toggle.
  const [activeTab, setActiveTab] = useAgentTab();
  const hiddenTabs = isTeamWalkAgentId(agent?.agent_id ?? agentId) ? WALK_HIDDEN_TABS : [];
  // A ?tab= deep link to a hidden tab shows the transcript.
  const tab: AgentTab = hiddenTabs.includes(activeTab) ? "transcript" : activeTab;

  if (discarded) {
    return (
      <div className="agent-detail">
        <div className="empty">{t("agents.detail.discarded")}</div>
      </div>
    );
  }

  return (
    <div className="agent-detail">
      <Breadcrumbs ancestors={resolvedAncestors} selected={agent} onSelect={onSelect} />
      {err && <div className="err">{err}</div>}
      {agent ? (
        <div className="agent-header">
          <div className="line1">
            <span className={`pill ${agent.status}`}>{agent.status}</span>
            {agent.interactive && (
              <span className="pill-interactive" title={t("agents.detail.interactiveTitle")}>
                {t("agents.detail.interactive")}
              </span>
            )}
            {agent.resident && (
              <span
                className="pill-resident"
                title={t("agents.detail.residentTitle")}
              >
                {t("agents.detail.resident")}
                {agent.resident_state ? ` · ${agent.resident_state}` : ""}
              </span>
            )}
            <RunTeamBadge run={agent} />
            <strong>{agent.agent || t("agents.detail.unknownAgent")}</strong>
            <code className="agent-id">{agent.agent_id}</code>
            {agent.status === "running" && (!isTeamWalkAgentId(agent.agent_id) || agent.run_id) && (
              <button
                className="cancel-btn"
                disabled={cancelInFlight}
                onClick={async () => {
                  setCancelInFlight(true);
                  try {
                    await stopRun(agent, "cancelled from UI");
                  } catch (e) {
                    setErr(e instanceof Error ? e.message : String(e));
                  } finally {
                    setCancelInFlight(false);
                  }
                }}
              >
                {cancelInFlight ? t("agents.detail.cancelling") : t("agents.detail.cancel")}
              </button>
            )}
            {agent.resident && agent.run_id && (
              // RFC BK P3 — operator control of a resident child. cancel-turn
              // stops the current turn (child stays alive); close terminates it.
              <>
                {agent.resident_state === "running" && (
                  <button
                    className="cancel-btn"
                    disabled={residentInFlight}
                    title={t("agents.detail.cancelTurnTitle")}
                    onClick={async () => {
                      setResidentInFlight(true);
                      try {
                        await cancelResidentChildTurn(agent.run_id);
                      } catch (e) {
                        setErr(e instanceof Error ? e.message : String(e));
                      } finally {
                        setResidentInFlight(false);
                      }
                    }}
                  >
                    {residentInFlight ? "…" : t("agents.detail.cancelTurn")}
                  </button>
                )}
                <button
                  className="cancel-btn"
                  disabled={residentInFlight}
                  title={t("agents.detail.closeResidentTitle")}
                  onClick={async () => {
                    setResidentInFlight(true);
                    try {
                      await closeResidentChild(agent.run_id);
                    } catch (e) {
                      setErr(e instanceof Error ? e.message : String(e));
                    } finally {
                      setResidentInFlight(false);
                    }
                  }}
                >
                  {residentInFlight ? "…" : t("agents.detail.closeResident")}
                </button>
              </>
            )}
            {agent.status === "running" && agent.run_id && (
              // Re-attach to a live (notably interactive/parked) run in the
              // terminal — the run kept executing after you navigated away.
              <Link className="resume-btn" to={`/run?attach=${encodeURIComponent(agent.run_id)}`}>
                {t("agents.detail.resumeInTerminal")}
              </Link>
            )}
          </div>
          {agent.status === "running" && (
            <div className="line-await">
              <ChildrenAwaitOrChip agent={agent} state={awaited} />
            </div>
          )}
          <div className="line2">
            <span>{agent.usage?.model || "—"}</span>
            <span>{t("agents.detail.user", { user: agent.user_id || "—" })}</span>
            {agent.parent_agent_id && (
              <span>
                {t("agents.detail.parent")}{" "}
                <Link
                  to={runRowHref(
                    agent.parent_run_id
                      ? { runId: agent.parent_run_id, agentId: agent.parent_agent_id }
                      : { agentId: agent.parent_agent_id },
                  )}
                >
                  <code>{agent.parent_agent_id.slice(0, 12)}…</code>
                </Link>
              </span>
            )}
            {agent.parent_run_id && (
              <span>
                {t("agents.detail.parentRun")}{" "}
                <Link to={parentRunHref(agent.parent_run_id)} title={t("agents.detail.parentRunTitle")}>
                  <code>{agent.parent_run_id.slice(0, 12)}…</code>
                </Link>
              </span>
            )}
            <span>
              {t("agents.detail.tokens", { in: agent.usage?.input_tokens ?? "?", out: agent.usage?.output_tokens ?? "?" })}
              {agent.usage?.cache_read_tokens ? t("agents.detail.cacheRead", { n: agent.usage.cache_read_tokens }) : ""}
            </span>
            {agent.completed_at && (
              <span>{durationLabel(agent.started_at, agent.completed_at, duration)}</span>
            )}
            <RunTraceLink run={agent} />
            <RunUsageFacts run={agent} events={events} />
            <RunContextMethod run={agent} />
            <RunClockFacts run={agent} />
          </div>
          {agent.error && <div className="agent-err">{t("agents.detail.error", { error: agent.error })}</div>}
          {agent.status === "configured" && (
            <DraftPanel
              agent={agent}
              onDraftChange={(draft) => setAgent({ ...agent, draft })}
              onDiscarded={() => setDiscarded(true)}
            />
          )}
        </div>
      ) : (
        <div className="empty">{t("agents.detail.loading")}</div>
      )}
      <AgentTabStrip tab={tab} onChange={setActiveTab} hidden={hiddenTabs} />
      {tab === "transcript" && agent?.retention === "none" && (
        // A no-trace run keeps only markers ({type, bytes}) for its events:
        // there is nothing to show as cards or terminal lines.
        <div className="no-trace-transcript" role="status">
          <strong>{t("agents.detail.noTraceTitle")}</strong> {t("agents.detail.noTraceBody")}
        </div>
      )}
      {tab === "transcript" && agent?.retention !== "none" && (
        <>
          <ViewToggle mode={viewMode} onChange={setViewMode} />
          {viewMode === "panels" ? (
            <div className="events">
              {renderedEvents.map((ev) => (
                <EventCard key={ev.seq} row={ev} t={t} f={f} />
              ))}
              <div ref={tailRef} />
            </div>
          ) : (
            <TerminalTranscript events={events} />
          )}
        </>
      )}
      {tab === "memory" && <MemoryTab agentName={agent?.agent ?? ""} />}
      {tab === "interrupts" && <InterruptsTab runID={agent?.run_id ?? ""} />}
      {tab === "channels" && <ChannelsTab agentName={agent?.agent ?? ""} />}
    </div>
  );
}

// RunTeamBadge marks a run that belongs to a team walk with the team's name,
// and says when the run's agent is one of the team's own — which exists only
// in the team's definition and cannot be started outside a walk of it.
export function RunTeamBadge({ run }: { run: Pick<Agent, "spec"> }) {
  const t = useAgentsT();
  const team = runTeamOf(run);
  if (!team) return null;
  return (
    <span
      className="pill-team"
      title={
        team.ownAgent
          ? t("agents.teamBadge.ownTitle", { team: team.team })
          : t("agents.teamBadge.walkTitle", { team: team.team })
      }
    >
      {t("agents.teamBadge.label", { team: team.team })}
    </span>
  );
}

// visible filters out events that are noise on the operator dashboard
// (started — purely a marker; usage — folded into the header;
// session/agent — side-channel ID announcements; user_input — the
// initial prompt, separately rendered in v0.8).
function visible(ev: TranscriptEvent): boolean {
  const t = ev.event?.type ?? ev.type;
  // v0.9.x: user_input + system_prompt are explicitly visible now —
  // they're the "what the agent received" cards that anchor the
  // transcript. Before v0.9.x user_input was filtered because there
  // was no renderer for it; the new switch branches in detailFor /
  // summaryFor / labelFor handle both.
  // prompt_snapshot is a store-side record read through
  // GET /v1/runs/{run_id}/prompt, not a timeline event; the system_prompt
  // and user_input cards already show what the agent received. turn_reasoning
  // is such a record too: which model wrote the thinking shown above it.
  return t !== "started" && t !== "usage" && t !== "session" && t !== "agent" && t !== "prompt_snapshot" && t !== "turn_reasoning";
}

// AwaitedState is what the agent is currently blocked on (or
// "running" if it's actively making progress / waiting on a
// provider response, which we can't distinguish from real CPU
// work from outside the loop).
type AwaitedState =
  | { kind: "running" }
  | { kind: "channel"; channel: string }
  | { kind: "interrupted"; op: string };

// deriveAwaitedState walks the transcript and identifies the last
// tool_call that hasn't received a matching tool_result. If that
// open call is a Channel.subscribe or an Interruption.ask, the
// agent is blocked on a long-poll; otherwise it's "running".
//
// Why look at unresolved tool_calls (not a server-side flag): the
// loomcycle loop doesn't currently surface "I'm inside a tool that
// is blocking on i/o" anywhere — the only signal is the absence of
// a tool_result for the most recent tool_call. The events stream
// already carries that signal; computing it client-side keeps the
// wire shape stable and avoids a server roundtrip. Note this is
// best-effort: if the operator filters events somehow, the
// derivation degrades to "running".
function deriveAwaitedState(events: TranscriptEvent[]): AwaitedState {
  const settledIDs = settledToolIds(events);
  // Walk from newest to oldest looking for an unresolved tool_call.
  for (let i = events.length - 1; i >= 0; i--) {
    const row = events[i];
    const ev = row.event ?? ({ type: row.type } as EventPayload);
    if (ev.type !== "tool_call" || !ev.tool_use) continue;
    if (settledIDs.has(ev.tool_use.id)) continue;
    const input = (ev.tool_use.input ?? {}) as Record<string, unknown>;
    if (ev.tool_use.name === "Channel" && input.op === "subscribe") {
      const channel = typeof input.channel === "string" ? input.channel : "?";
      return { kind: "channel", channel };
    }
    if (ev.tool_use.name === "Interruption") {
      const op = typeof input.op === "string" ? input.op : "";
      // v0.8.16 emits kind="question" for every blocking ask, but
      // call sites may set kind explicitly in future versions —
      // prefer it when present, fall back to a human-friendly
      // mapping of op.
      const kind = typeof input.kind === "string" ? input.kind : op === "ask" ? "question" : op;
      return { kind: "interrupted", op: kind || "?" };
    }
    // First unresolved tool_call is neither Channel nor Interruption
    // — agent is doing normal tool work. Stop walking; no blocking
    // state.
    return { kind: "running" };
  }
  return { kind: "running" };
}

// ChildrenAwaitOrChip shows a run parked for its background (poll-mode)
// children — which the server reports, and the transcript walk below cannot
// see — naming each child with a link to its run; any other running run gets
// the transcript-derived chip.
export function ChildrenAwaitOrChip({ agent, state }: { agent: Pick<Agent, "status" | "awaited_state" | "awaited_on">; state: AwaitedState }) {
  const t = useAgentsT();
  const w = awaitedChildrenOf(agent);
  if (!w) return <AwaitChip state={state} />;
  return (
    <span className="await-chip await-chip-children" title={t("agents.children.title")}>
      {t("agents.children.waiting")}
      {w.runIds.map((id) => (
        <Link key={id} to={runRowHref({ runId: id, agentId: "" })}>
          <code>{id}</code>
        </Link>
      ))}
      {w.more > 0 && <span>{t("agents.children.more", { count: w.more })}</span>}
    </span>
  );
}

// RunUsageFacts adds the run's context gauge and throughput to its header,
// from the usage rows the run persisted (one per model call) — the same frames
// the live terminal reads, so the two show the same numbers.
//
// The gauge is the LATEST call's prompt against the window, not the peak: it
// is what the runtime itself measures its distillation gate against, it drops
// after a compaction (a peak would keep reporting a window the run no longer
// fills), and it is what a continuation of the run starts from. The rate is
// the latest call's while the run is live and the run's average once it ends.
export function RunUsageFacts({
  run,
  events,
}: {
  run: Pick<Agent, "run_id" | "status">;
  events: TranscriptEvent[];
}) {
  // The transcript is the SESSION's — every run of it — so read this run's rows.
  const m = useMemo(() => metricsFromEvents(events, run.run_id), [events, run.run_id]);
  if (m.calls === 0) return null;
  return (
    <>
      <ContextMeter used={m.contextTokens} max={m.maxContextTokens} />
      <RunRate metrics={m} mode={run.status === "running" ? "latest" : "average"} />
    </>
  );
}

// RunClockFacts shows a code agent's time budget beside the run's other facts:
// the budget its definition or run set, and — once the run has paused — the
// active time used against it, the time spent waiting (which never counts)
// and how long the run had lived, as of that pause.
export function RunClockFacts({ run }: { run: Pick<Agent, "spec" | "usage"> }) {
  const t = useAgentsT();
  const c = runClockOf(run);
  if (!c) return null;
  const budget =
    c.budgetSeconds !== undefined ? shortDuration(c.budgetSeconds * 1000) : t("agents.clock.operatorDefault");
  const p = c.atLastPause;
  return (
    <span className="run-clock" title={t("agents.clock.title")}>
      {t("agents.clock.budget", { budget })}
      {p && (
        <>
          {" · "}
          {t("agents.clock.atLastPause", {
            used: shortDuration(p.activeMs),
            waited: shortDuration(p.waitedMs),
            lived: shortDuration(p.wallMs),
          })}
        </>
      )}
    </span>
  );
}

// AwaitChip renders one of three pills next to a running agent's
// status. Colour comes from CSS class — see styles.css .await-chip.*.
function AwaitChip({ state }: { state: AwaitedState }) {
  const t = useAgentsT();
  if (state.kind === "channel") {
    return (
      <span className="await-chip await-chip-channel">
        {t("agents.await.channel")} <code>{state.channel}</code>
      </span>
    );
  }
  if (state.kind === "interrupted") {
    return (
      <span className="await-chip await-chip-interrupted">
        {t("agents.await.interrupted")} <code>{state.op}</code>
      </span>
    );
  }
  return <span className="await-chip await-chip-running">{t("agents.await.running")}</span>;
}

// coalesceText folds runs of consecutive `text` (and `thinking`) events
// into a single merged event for rendering. Providers that stream one
// token per delta (DeepSeek, Ollama Cloud) used to produce hundreds of
// single-token cards per run — illegible in the operator dashboard.
// The backend now coalesces at the driver level (PR addressing
// r_935214273f141fb9 on 2026-05-17), but the UI keeps its own pass for
// two reasons: (1) historical transcripts persisted pre-fix still
// contain per-token rows that we want to render compactly, (2) the
// driver's 64-byte threshold still produces ~phrase-sized chunks
// which look better as one paragraph than as many cards.
//
// The merged event reuses the FIRST input event's seq (React key) and
// ts_ns (timestamp label). text is concatenated in order, preserving
// whitespace exactly as the provider wrote it. Only consecutive
// same-type events merge; a tool_call between two text events is a
// hard boundary.
function coalesceText(events: TranscriptEvent[]): TranscriptEvent[] {
  const out: TranscriptEvent[] = [];
  for (const ev of events) {
    const last = out[out.length - 1];
    const kind = ev.event?.type ?? ev.type;
    const lastKind = last ? (last.event?.type ?? last.type) : "";
    if (last && (kind === "text" || kind === "thinking") && kind === lastKind) {
      // Append text to the existing merged event. Clone rather than
      // mutate so React's reference equality picks up the change.
      out[out.length - 1] = {
        ...last,
        event: { ...last.event, text: (last.event?.text ?? "") + (ev.event?.text ?? "") },
      };
    } else {
      out.push(ev);
    }
  }
  return out;
}

// EventCard renders one transcript row as a collapsed panel by
// default — first-line summary + a "▶" affordance — that expands on
// click to show the full text / inputs / outputs / tool params.
// Operators scrolling a long transcript see the shape of the run
// without a wall of text; clicking dives into a specific event.
function EventCard({ row, t, f }: { row: TranscriptEvent; t: AgentsT; f: Formatters }) {
  const [open, setOpen] = useState(false);
  // copyState shows feedback after click: idle → copied → idle.
  // "error" fires when the clipboard API is blocked (insecure
  // origin, no document focus, etc.) so the operator sees that
  // copy didn't happen instead of silently swallowing.
  const [copyState, setCopyState] = useState<"idle" | "copied" | "error">("idle");
  const ev = row.event ?? ({ type: row.type } as EventPayload);
  const kind = ev.type ?? row.type;

  const rt = useRunsT();
  const summary = summaryFor(ev, row, t, rt);
  const detail = detailFor(ev, row, t);

  const toggle = () => setOpen((v) => !v);

  const copyPayload = async (e: ReactMouseEvent) => {
    e.stopPropagation(); // don't collapse the card on copy click
    const text = textPayloadFor(ev, row);
    try {
      await navigator.clipboard.writeText(text);
      setCopyState("copied");
      window.setTimeout(() => setCopyState("idle"), 1200);
    } catch {
      setCopyState("error");
      window.setTimeout(() => setCopyState("idle"), 1500);
    }
  };

  return (
    <div
      className={`ev ev-${kind} ${ev.is_error ? "err" : ""} ${open ? "open" : ""}`}
      onClick={toggle}
      role="button"
      tabIndex={0}
      onKeyDown={(e) => {
        if (e.key === "Enter" || e.key === " ") {
          e.preventDefault();
          toggle();
        }
      }}
    >
      <div className="ev-header">
        <span className="caret">{open ? "▼" : "▶"}</span>
        <span className="kind">{labelFor(ev, row, t)}</span>
        {!open && <span className="summary">{summary}</span>}
        {row.ts_ns > 0 && <span className="ts">{formatTime(row.ts_ns, f)}</span>}
      </div>
      {open && (
        <div className="ev-detail">
          <button
            type="button"
            className={`copy-btn copy-state-${copyState}`}
            onClick={copyPayload}
            aria-label={t("agents.event.copyAria")}
            title={
              copyState === "copied"
                ? t("agents.event.copiedTitle")
                : copyState === "error"
                  ? t("agents.event.copyFailedTitle")
                  : t("agents.event.copyTitle")
            }
          >
            {copyState === "copied" ? t("agents.event.copied") : copyState === "error" ? "✗" : t("agents.event.copy")}
          </button>
          {detail}
        </div>
      )}
    </div>
  );
}

// textPayloadFor produces the plain-text representation copied to
// the clipboard when the operator hits the copy button on an
// expanded EventCard. Each branch mirrors detailFor's React render
// but in flat text — keeps tool input/result/usage/etc. captured
// without leaking React's escape-sequence artifacts.
function textPayloadFor(ev: EventPayload, row?: TranscriptEvent): string {
  switch (ev.type) {
    case "text":
    case "thinking":
      return ev.text ?? "";
    case "tool_call": {
      const t = ev.tool_use;
      const head = `tool: ${t?.name ?? "?"}${t?.id ? `  id: ${t.id}` : ""}`;
      const input = `input:\n${prettyJSON(t?.input)}`;
      return `${head}\n${input}`;
    }
    case "tool_result":
      return ev.text ?? "";
    case "error":
      return ev.error ?? "";
    case "retry":
      return JSON.stringify(ev.retry ?? {}, null, 2);
    case "done": {
      const lines = [`stop_reason: ${ev.stop_reason ?? "?"}`];
      if (ev.reasoning) lines.push("", "reasoning:", ev.reasoning);
      if (ev.usage) lines.push("", "usage:", JSON.stringify(ev.usage, null, 2));
      return lines.join("\n");
    }
    case "user_input": {
      // Filter out role="system" segments — the agent's system prompt
      // is already surfaced by the dedicated system_prompt card; showing
      // it again here makes the operator scroll past it to find what
      // was actually said to the agent. Sub-agent spawns + run-creation
      // paths prepend a system segment for provider wire-shape reasons
      // (see server.go runSubAgent), but the operator dashboard wants
      // the "user said" view.
      const segs = promptSegments(row?.payload).filter((s) => s.role === "user");
      return JSON.stringify(segs, null, 2);
    }
    case "system_prompt": {
      const p = row?.payload as SystemPromptPayload | undefined;
      if (!p) return "";
      const lines = [p.system_prompt ?? ""];
      if (p.agent_def_id) lines.push("", `agent_def_id: ${p.agent_def_id}`);
      if (p.skill_def_ids) {
        lines.push("", `skill_def_ids: ${JSON.stringify(p.skill_def_ids, null, 2)}`);
      }
      return lines.join("\n");
    }
    default:
      return JSON.stringify(ev, null, 2);
  }
}

// labelFor is the small uppercase tag on the left side of each card.
// Tool calls embed the tool name to reduce the click-to-discover
// distance for "what tool was this".
function labelFor(ev: EventPayload, _row: TranscriptEvent | undefined, t: AgentsT): string {
  switch (ev.type) {
    case "tool_call":
      return `tool_call · ${ev.tool_use?.name ?? "?"}`;
    case "tool_result":
      return ev.is_error ? t("agents.event.toolResultError") : "tool_result";
    case "done":
      return `done · ${ev.stop_reason ?? "?"}`;
    case "retry":
      return `retry · ${ev.retry?.reason ?? ""}`.trim();
    case "user_input":
      return t("agents.event.inputUser");
    case "system_prompt":
      return t("agents.event.inputSystem");
    case "app_call": {
      const a = appCallsOf(ev)[0];
      return a ? t("agents.event.appCall", { workspace: a.workspace || a.workspace_id }) : "app_call";
    }
    default:
      return ev.type ?? "?";
  }
}

// summaryFor is the one-line preview shown when the card is
// collapsed. Keeps the transcript scannable; full content opens on
// click.
function summaryFor(
  ev: EventPayload,
  row: TranscriptEvent | undefined,
  t: AgentsT,
  rt: RunsT = englishRunsT,
): string {
  switch (ev.type) {
    case "text":
    case "thinking":
      return firstLine(ev.text ?? "", 200);
    case "tool_call": {
      const args = ev.tool_use?.input;
      if (!args) return t("agents.event.noArgs");
      const json = typeof args === "string" ? args : JSON.stringify(args);
      return firstLine(json, 200);
    }
    case "tool_result":
      return firstLine(ev.text ?? "", 200);
    case "error":
      return firstLine(ev.error ?? "", 200);
    case "retry": {
      const r = ev.retry ?? {};
      return t("agents.event.retry", {
        provider: r.provider ?? "?",
        attempt: r.attempt ?? "?",
        wait: r.wait_ms ?? "?",
      });
    }
    case "done":
      return ev.usage
        ? t("agents.event.usage", { in: ev.usage.input_tokens ?? 0, out: ev.usage.output_tokens ?? 0 }) +
            (ev.usage.model ? ` · ${ev.usage.model}` : "")
        : "";
    case "user_input": {
      const segs = promptSegments(row?.payload);
      // Surface the first user-role content text (the prompt the
      // caller sent). Skip system-role segments — those duplicate the
      // AgentDef prompt that the separate system_prompt card surfaces.
      const userSeg = segs.find((s) => s.role === "user");
      const text = userSeg?.content?.[0]?.text ?? "";
      return firstLine(text, 200);
    }
    case "system_prompt": {
      const p = row?.payload as SystemPromptPayload | undefined;
      return firstLine(p?.system_prompt ?? "", 200);
    }
    case "file_captured":
      return fileCapturedLine(ev.file);
    case "file_stored":
      return fileStoredLine(ev.file, rt);
    case "transcription":
      return transcriptionLine(ev.transcription);
    case "app_call":
      return appCallGroupLine(appCallsOf(ev), rt);
    default:
      return "";
  }
}

// detailFor is the full content shown when the card is expanded.
// Returns React nodes so each event type can format its payload how
// it wants (raw text, pretty-printed JSON, etc).
function detailFor(ev: EventPayload, row: TranscriptEvent | undefined, t: AgentsT): ReactNode {
  switch (ev.type) {
    case "text":
    case "thinking":
      return <pre className="full-text">{ev.text ?? ""}</pre>;
    case "tool_call":
      return (
        <div className="tool-detail">
          <div className="tool-meta">
            <span>{t("agents.event.name")}</span> <code>{ev.tool_use?.name ?? "?"}</code>
            {ev.tool_use?.id && (
              <>
                {" · "}
                <span>{t("agents.event.id")}</span> <code>{ev.tool_use.id}</code>
              </>
            )}
          </div>
          <div className="tool-params">
            <span>{t("agents.event.input")}</span>
            <pre className="full-text">{prettyJSON(ev.tool_use?.input)}</pre>
          </div>
        </div>
      );
    case "tool_result":
      return <pre className="full-text">{ev.text ?? ""}</pre>;
    case "error":
      return <pre className="full-text">{ev.error ?? ""}</pre>;
    case "retry":
      return (
        <pre className="full-text">
          {JSON.stringify(ev.retry ?? {}, null, 2)}
        </pre>
      );
    case "done":
      return (
        <div>
          <div>{/* i18n-allow: event field key */}stop_reason: {ev.stop_reason ?? "?"}</div>
          {ev.reasoning && (
            <div>
              <strong>{t("agents.event.reasoningTrace")}</strong>
              <pre className="full-text">{ev.reasoning}</pre>
            </div>
          )}
          {ev.usage && (
            <pre className="full-text">{JSON.stringify(ev.usage, null, 2)}</pre>
          )}
        </div>
      );
    case "user_input": {
      const segs = promptSegments(row?.payload).filter((s) => s.role === "user");
      return (
        <div className="user-input-detail">
          {segs.map((seg, i) => (
            <div key={i} className="user-input-segment">
              {seg.content?.map((c, j) => (
                <pre key={j} className="full-text">{c.text ?? JSON.stringify(c)}</pre>
              ))}
            </div>
          ))}
        </div>
      );
    }
    case "system_prompt": {
      const p = row?.payload as SystemPromptPayload | undefined;
      if (!p) {
        return <pre className="full-text">{t("agents.event.noPayload")}</pre>;
      }
      return (
        <div className="system-prompt-detail">
          <pre className="full-text">{p.system_prompt ?? ""}</pre>
          {(p.agent_def_id || p.skill_def_ids) && (
            <div className="system-prompt-provenance">
              {p.agent_def_id && (
                <div>
                  <span>{/* i18n-allow: field key */}agent_def_id:</span> <code>{p.agent_def_id}</code>
                </div>
              )}
              {p.skill_def_ids && Object.keys(p.skill_def_ids).length > 0 && (
                <div>
                  <span>{/* i18n-allow: field key */}skill_def_ids:</span>
                  <pre className="full-text">{JSON.stringify(p.skill_def_ids, null, 2)}</pre>
                </div>
              )}
            </div>
          )}
        </div>
      );
    }
    case "file_captured": {
      const runId = ev.file?.run_id || row?.run_id || "";
      return (
        <div>
          {ev.file?.ref && runId && <InboxDownloadButton runId={runId} fileRef={ev.file.ref} />}
          <pre className="full-text">{JSON.stringify(ev, null, 2)}</pre>
        </div>
      );
    }
    case "file_stored": {
      const dl = volumeDownloadPath(ev.file);
      return (
        <div>
          {dl && <VolumeDownloadButton downloadPath={dl} />}
          <pre className="full-text">{JSON.stringify(ev, null, 2)}</pre>
        </div>
      );
    }
    default:
      return <pre className="full-text">{JSON.stringify(ev, null, 2)}</pre>;
  }
}

function firstLine(s: string, max: number): string {
  if (!s) return "";
  const nl = s.indexOf("\n");
  let line = nl >= 0 ? s.slice(0, nl) : s;
  if (line.length > max) line = line.slice(0, max) + "…";
  return line;
}

function prettyJSON(v: unknown): string {
  if (v == null) return "";
  if (typeof v === "string") return v;
  try {
    return JSON.stringify(v, null, 2);
  } catch {
    return String(v);
  }
}

function formatTime(ns: number, f: Formatters): string {
  if (!ns) return "";
  return f.time(Math.floor(ns / 1_000_000), true);
}

function durationLabel(startedAt: string, completedAt: string, duration: (ms: number) => string): string {
  const a = new Date(startedAt).getTime();
  const b = new Date(completedAt).getTime();
  if (!Number.isFinite(a) || !Number.isFinite(b)) return "";
  return duration(b - a);
}
