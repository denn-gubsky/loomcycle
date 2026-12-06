import { useCallback, useEffect, useMemo, useState } from "react";
import { Link } from "react-router-dom";
import {
  type Agent,
  type InterruptRow,
  type RunBreakpoints,
  cancelRun,
  getRun,
  getRunBreakpoints,
  listRunInterrupts,
  listWalkRuns,
  renderTeamDiagram,
  resolveInterrupt,
  reviewRun,
  setRunBreakpoints,
  streamWalkRunStates,
} from "../api";
import { useTheme } from "../hooks/useTheme";
import { useMermaidSvg } from "../hooks/useMermaidSvg";
import { runRowHref } from "../lib/runLineage";
import {
  type WalkRunRow,
  type WalkTeam,
  type WalkView,
  boardDocuments,
  currentState,
  durationMs,
  emptyWalk,
  foldWalk,
  graphCaption,
  holdSecondsLeft,
  httpStatusOf,
  isTerminal,
  parseBreakpointList,
  parseBreakpointPause,
  parseReviewTTL,
  teamNameOf,
  visitGroups,
  walkTeamOf,
  walkVarsOf,
  watchWalk,
} from "../lib/walkView";
import { useFormat } from "@loomcycle/i18n";
import { useAgentsT, useCountdown, useDuration, walkMessages, type AgentsT } from "../i18n/agents";

// TeamWalkPane is the runs page's detail pane for a team walk (a run filed
// under agent_id "team:<name>"). It shows the walk's header, the team diagram
// with the current state outlined, every member run grouped by state visit,
// and — while the walk is live — its review holds, breakpoint pauses,
// breakpoint arming and cancel. Members link to their own run, which opens
// the ordinary AgentDetailPane.
//
// The container below owns the fetching; TeamWalkView renders from props so
// it can be tested without a server.

const POLL_MS = 5_000;

export type BreakpointsState =
  | { kind: "loading" }
  | { kind: "ready"; data: RunBreakpoints }
  | { kind: "unavailable"; reason: string };

export type GraphState =
  | { kind: "loading" }
  // A runs:read-only principal cannot read TeamDefs (403): no graph at all.
  | { kind: "hidden" }
  | { kind: "error"; message: string }
  | { kind: "ready"; source: string; svg: string; renderErr: string };

export interface WalkActions {
  review: (memberRunId: string, decision: "approve" | "reject", feedback?: string) => Promise<void>;
  resolvePause: (interruptId: string, answer: string) => Promise<void>;
  saveBreakpoints: (breakpoints: string[], reviewTTLSeconds: number) => Promise<void>;
  cancelWalk: () => Promise<void>;
}

export default function TeamWalkPane({ runId }: { runId: string }) {
  const t = useAgentsT();
  const { theme } = useTheme();
  const [walk, setWalk] = useState<Agent | null>(null);
  const [view, setView] = useState<WalkView>(() => emptyWalk(runId));
  const [err, setErr] = useState<string | null>(null);
  const [interrupts, setInterrupts] = useState<InterruptRow[]>([]);
  const [breakpoints, setBreakpoints] = useState<BreakpointsState>({ kind: "loading" });
  const [diagram, setDiagram] = useState<
    { kind: "loading" } | { kind: "hidden" } | { kind: "error"; message: string } | { kind: "ready"; source: string }
  >({ kind: "loading" });
  const [now, setNow] = useState(() => Date.now());
  // Bumped after an action so the pending pauses and arming are re-read now
  // rather than on the next poll.
  const [refresh, setRefresh] = useState(0);

  // A new selection starts from nothing: the previous walk's rows must not
  // linger under the new header.
  useEffect(() => {
    setWalk(null);
    setView(emptyWalk(runId));
    setErr(null);
    setInterrupts([]);
    setBreakpoints({ kind: "loading" });
    setDiagram({ kind: "loading" });
  }, [runId]);

  useEffect(
    () =>
      watchWalk(
        {
          listPage: (cursor, signal) => listWalkRuns(runId, cursor, signal),
          stream: (userId, onEvent, signal) => streamWalkRunStates(userId, runId, onEvent, signal),
          readWalk: () => getRun(runId),
        },
        runId,
        {
          onRows: (rows) => setView((v) => (v.walkRunId === runId ? foldWalk(v, rows) : v)),
          onWalk: (a) => {
            setWalk(a);
            setErr(null);
          },
          onError: (e) => setErr(e instanceof Error ? e.message : String(e)),
        },
        { pollMs: POLL_MS },
      ),
    [runId],
  );

  const live = walk?.status === "running";

  // Pending pauses are questions asked on the walk's own run.
  useEffect(() => {
    if (!live) {
      setInterrupts([]);
      return;
    }
    let cancelled = false;
    const read = () =>
      listRunInterrupts(runId, "pending")
        .then((r) => {
          if (!cancelled) setInterrupts(r.interrupts ?? []);
        })
        .catch(() => {
          // Not fatal: the timeline and graph still work without them.
          if (!cancelled) setInterrupts([]);
        });
    void read();
    const t = window.setInterval(read, POLL_MS);
    return () => {
      cancelled = true;
      window.clearInterval(t);
    };
  }, [runId, live, refresh]);

  // The arming lives in memory on the walk's replica, live walks only.
  useEffect(() => {
    if (!live) return;
    let cancelled = false;
    getRunBreakpoints(runId)
      .then((data) => {
        if (!cancelled) setBreakpoints({ kind: "ready", data });
      })
      .catch((e) => {
        if (!cancelled) setBreakpoints({ kind: "unavailable", reason: breakpointsUnavailableReason(e, t) });
      });
    return () => {
      cancelled = true;
    };
    // t is left out: a language switch need not re-read the breakpoints.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [runId, live, refresh]);

  // The walk's own record of what it ran. The version id draws the version
  // the walk ran, and reaches a team in another tenant, which the name cannot:
  // the server resolves a name in the caller's tenant only.
  const team = walk ? walkTeamOf(walk) : undefined;
  const teamName = team?.name ?? "";
  const teamDefId = team?.defId;
  const highlight = useMemo(() => currentState(view, interrupts), [view, interrupts]);

  // Once refused, the principal cannot read TeamDefs: stop asking on every
  // state change. A new selection resets it.
  const graphRefused = diagram.kind === "hidden";
  useEffect(() => {
    if (!teamName || graphRefused) return;
    let cancelled = false;
    renderTeamDiagram({ name: teamName, defId: teamDefId }, highlight)
      .then((d) => {
        if (!cancelled) setDiagram({ kind: "ready", source: d.diagram });
      })
      .catch((e) => {
        if (cancelled) return;
        setDiagram(httpStatusOf(e) === 403 ? { kind: "hidden" } : { kind: "error", message: e instanceof Error ? e.message : String(e) });
      });
    return () => {
      cancelled = true;
    };
  }, [teamName, teamDefId, highlight, graphRefused]);

  const { svg, renderErr } = useMermaidSvg(diagram.kind === "ready" ? diagram.source : undefined, theme, "walk-mmd");
  const graph: GraphState = diagram.kind === "ready" ? { kind: "ready", source: diagram.source, svg, renderErr } : diagram;

  // The review countdowns tick only while some hold has a deadline.
  const anyDeadline = live && [...view.members.values()].some((m) => m.awaited === "review" && m.holdExpiresAt);
  useEffect(() => {
    if (!anyDeadline) return;
    const t = window.setInterval(() => setNow(Date.now()), 1_000);
    return () => window.clearInterval(t);
  }, [anyDeadline]);

  const bump = useCallback(() => setRefresh((n) => n + 1), []);
  const actions: WalkActions = useMemo(
    () => ({
      review: async (memberRunId, decision, feedback) => {
        await reviewRun(memberRunId, decision, feedback);
        bump();
      },
      resolvePause: async (interruptId, answer) => {
        await resolveInterrupt(runId, interruptId, answer);
        bump();
      },
      saveBreakpoints: async (bps, ttl) => {
        const data = await setRunBreakpoints(runId, { breakpoints: bps, review_ttl_seconds: ttl });
        setBreakpoints({ kind: "ready", data });
      },
      cancelWalk: async () => {
        await cancelRun(runId, "cancelled from UI");
        bump();
      },
    }),
    [runId, bump],
  );

  return (
    <TeamWalkView
      runId={runId}
      walk={walk}
      view={view}
      err={err}
      interrupts={interrupts}
      breakpoints={breakpoints}
      graph={graph}
      highlight={highlight}
      now={now}
      actions={actions}
    />
  );
}

function breakpointsUnavailableReason(e: unknown, t: AgentsT): string {
  switch (httpStatusOf(e)) {
    case 404:
      return t("agents.walk.bpNotHere");
    case 403:
      return t("agents.walk.bpForbidden");
    case 503:
      return t("agents.walk.bpDisabled");
    default:
      return e instanceof Error ? e.message : String(e);
  }
}

export interface TeamWalkViewProps {
  runId: string;
  walk: Agent | null;
  view: WalkView;
  err?: string | null;
  interrupts: InterruptRow[];
  breakpoints: BreakpointsState;
  graph: GraphState;
  highlight?: string;
  now: number;
  actions: WalkActions;
}

export function TeamWalkView(p: TeamWalkViewProps) {
  const t = useAgentsT();
  const { walk, view } = p;
  const live = walk?.status === "running";
  const groups = useMemo(() => visitGroups(view), [view]);
  const docs = useMemo(() => boardDocuments(view), [view]);
  return (
    <div className="agent-detail team-walk">
      {p.err && <div className="err">{p.err}</div>}
      {walk ? (
        <WalkHeader walk={walk} live={live} onCancel={p.actions.cancelWalk} docs={docs} />
      ) : (
        <div className="empty">{t("agents.walk.loading")}</div>
      )}
      {live && <PausePanel interrupts={p.interrupts} onResolve={p.actions.resolvePause} />}
      <WalkGraph graph={p.graph} highlight={p.highlight} team={walk ? walkTeamOf(walk) : undefined} />
      {live && <BreakpointsEditor state={p.breakpoints} onSave={p.actions.saveBreakpoints} />}
      <VisitTimeline groups={groups} live={live} now={p.now} onReview={p.actions.review} />
    </div>
  );
}

function WalkHeader({
  walk,
  live,
  onCancel,
  docs,
}: {
  walk: Agent;
  live: boolean;
  onCancel: () => Promise<void>;
  docs: { documentId: string; scope: string }[];
}) {
  const t = useAgentsT();
  const f = useFormat();
  const duration = useDuration();
  const formatInstant = (s: string | null | undefined): string => (s ? f.dateTime(s) : "—");
  const finalText = walk.result?.final_text;
  const vars = walkVarsOf(walk);
  const ms = durationMs(walk.started_at, walk.completed_at ?? undefined);
  return (
    <div className="agent-header">
      <div className="line1">
        <span className={`pill ${walk.status}`}>{walk.status}</span>
        {walk.live && <span className="live-run-busy-dot" title={t("agents.walk.liveTitle")} />}
        <strong>{t("agents.walk.team", { team: teamNameOf(walk.agent_id) })}</strong>
        <code className="agent-id">{walk.run_id}</code>
        {live && (
          <ConfirmButton
            label={t("agents.walk.cancelWalk")}
            confirmLabel={t("agents.walk.confirmCancel")}
            keepLabel={t("agents.walk.keepRunning")}
            onConfirm={onCancel}
          />
        )}
      </div>
      <div className="line2">
        <span>{t("agents.walk.started", { time: formatInstant(walk.started_at) })}</span>
        {walk.completed_at && <span>{t("agents.walk.finished", { time: formatInstant(walk.completed_at) })}</span>}
        <span>{ms !== undefined ? duration(ms) : live ? t("agents.walk.running") : ""}</span>
        <span>{t("agents.walk.user", { user: walk.user_id || "—" })}</span>
        {walk.parent_run_id && (
          <span>
            {t("agents.walk.parentRun")}{" "}
            <Link to={runRowHref({ runId: walk.parent_run_id, agentId: walk.parent_agent_id ?? "" })}>
              <code>{walk.parent_run_id.slice(0, 12)}…</code>
            </Link>
          </span>
        )}
        {docs.map((d) => (
          <span key={d.documentId}>
            {t("agents.walk.board")}{" "}
            <Link to={`/documents/${encodeURIComponent(d.documentId)}?scope=${encodeURIComponent(d.scope)}`}>
              <code>{d.documentId.slice(0, 12)}…</code>
            </Link>
          </span>
        ))}
      </div>
      {walk.error && <div className="agent-err">{t("agents.walk.error", { error: walk.error })}</div>}
      {vars.length > 0 && (
        <details className="team-walk-vars">
          <summary>{t("agents.walk.varsSet", { count: vars.length })}</summary>
          <p className="team-walk-muted">{t("agents.walk.varsOthers")}</p>
          <dl>
            {vars.map(([name, value]) => (
              <div key={name}>
                <dt>
                  <code>{name}</code>
                </dt>
                <dd>{value === "" ? <span className="team-walk-muted">{t("agents.walk.empty")}</span> : <pre>{value}</pre>}</dd>
              </div>
            ))}
          </dl>
        </details>
      )}
      {finalText && (
        <details className="team-walk-result" open>
          <summary>{t("agents.walk.result")}</summary>
          <pre>{finalText}</pre>
        </details>
      )}
    </div>
  );
}

function WalkGraph({ graph, highlight, team }: { graph: GraphState; highlight?: string; team?: WalkTeam }) {
  const t = useAgentsT();
  const [showSource, setShowSource] = useState(false);
  if (graph.kind === "hidden") return null;
  const caption = graphCaption(team, walkMessages(t));
  return (
    <section className="team-walk-section team-walk-graph">
      <h3>
        {t("agents.walk.graph")}
        {highlight ? (
          <>
            {" "}
            <span className="team-walk-muted">{t("agents.walk.currentState")}</span> <code>{highlight}</code>
          </>
        ) : null}
      </h3>
      {caption && <p className="team-walk-muted">{caption}</p>}
      {graph.kind === "loading" && <p className="team-walk-muted">{t("agents.walk.loadingDiagram")}</p>}
      {graph.kind === "error" && <div className="err">{t("agents.walk.diagramUnavailable", { error: graph.message })}</div>}
      {graph.kind === "ready" && (
        <>
          {graph.renderErr && <div className="err">{t("agents.walk.renderFailed", { error: graph.renderErr })}</div>}
          {graph.svg && (
            // Safe as innerHTML: server-sanitized source rendered with mermaid's
            // strict security level (see useMermaidSvg).
            <div className="team-walk-svg" dangerouslySetInnerHTML={{ __html: graph.svg }} />
          )}
          <button type="button" onClick={() => setShowSource((s) => !s)}>
            {showSource ? t("agents.walk.hideSource") : t("agents.walk.viewSource")}
          </button>
          {(showSource || (!graph.svg && !graph.renderErr)) && <pre className="team-walk-source">{graph.source}</pre>}
        </>
      )}
    </section>
  );
}

function VisitTimeline({
  groups,
  live,
  now,
  onReview,
}: {
  groups: ReturnType<typeof visitGroups>;
  live: boolean;
  now: number;
  onReview: WalkActions["review"];
}) {
  const t = useAgentsT();
  return (
    <section className="team-walk-section">
      <h3>{t("agents.walk.visits")}</h3>
      {groups.length === 0 ? (
        <p className="team-walk-muted">{t("agents.walk.noMembers")}</p>
      ) : (
        groups.map((g) => (
          <div key={g.key} className="team-walk-visit">
            <div className="team-walk-visit-head">
              <span className="team-walk-visit-n">#{g.visit || "?"}</span> <code>{g.state || t("agents.walk.noState")}</code>{" "}
              <span className="team-walk-muted">
                {t("agents.walk.runs", { count: g.memberCount })}
                {g.members.length > g.memberCount &&
                  t("agents.walk.subAgents", { count: g.members.length - g.memberCount })}
              </span>
            </div>
            <ul className="team-walk-members">
              {g.members.map((m) => (
                <MemberRow key={m.runId} m={m} depth={g.depth.get(m.runId) ?? 0} live={live} now={now} onReview={onReview} />
              ))}
            </ul>
          </div>
        ))
      )}
    </section>
  );
}

function MemberRow({
  m,
  depth,
  live,
  now,
  onReview,
}: {
  m: WalkRunRow;
  /** 0 for a member; how deep under its member a sub-agent is. */
  depth: number;
  live: boolean;
  now: number;
  onReview: WalkActions["review"];
}) {
  const t = useAgentsT();
  const duration = useDuration();
  const countdown = useCountdown();
  const held = !isTerminal(m.status) && m.awaited === "review";
  const left = held ? holdSecondsLeft(m.holdExpiresAt, now) : undefined;
  const ended = m.completedAt ?? (isTerminal(m.status) ? m.ts : undefined);
  const durMs = durationMs(m.startedAt, ended ?? (live ? now : undefined));
  const dur = durMs !== undefined ? duration(durMs) : "";
  return (
    <li className="team-walk-member" style={depth > 0 ? { marginLeft: `${depth * 1.5}rem` } : undefined}>
      <div className="team-walk-member-line">
        {depth > 0 && <span className="team-walk-muted">{t("agents.walk.subAgent")}</span>}
        {m.waveId && <span className="team-walk-muted">[{m.waveIndex ?? 0}]</span>}
        <span className={`pill ${m.status}`}>{m.status}</span>
        <Link to={runRowHref({ runId: m.runId, agentId: m.agentId })}>
          <strong>{m.agent || m.agentId}</strong>
        </Link>
        {m.awaited && !isTerminal(m.status) && (
          <span className={`await-chip ${m.awaited === "review" ? "await-chip-interrupted" : "await-chip-channel"}`}>
            {m.awaited === "review" ? t("agents.walk.awaitingReview") : t("agents.walk.awaiting", { what: m.awaited })}
            {m.awaitedOn && m.awaited !== "review" ? <code>{m.awaitedOn}</code> : null}
          </span>
        )}
        {left !== undefined && (
          <span className="team-walk-countdown" title={t("agents.walk.holdTitle", { time: m.holdExpiresAt ?? "" })}>
            {t("agents.walk.left", { time: countdown(left) })}
          </span>
        )}
        <span className="team-walk-muted">
          {t("agents.walk.tokens", { in: m.inputTokens ?? "—", out: m.outputTokens ?? "—" })}
        </span>
        {dur && <span className="team-walk-muted">{dur}</span>}
      </div>
      {m.error && <div className="agent-err">{t("agents.walk.error", { error: m.error })}</div>}
      {live && held && <ReviewControls runId={m.runId} onReview={onReview} />}
    </li>
  );
}

function ReviewControls({ runId, onReview }: { runId: string; onReview: WalkActions["review"] }) {
  const t = useAgentsT();
  const [rejecting, setRejecting] = useState(false);
  const [feedback, setFeedback] = useState("");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const run = async (decision: "approve" | "reject") => {
    setBusy(true);
    setErr(null);
    try {
      await onReview(runId, decision, decision === "reject" ? feedback.trim() || undefined : undefined);
      setRejecting(false);
      setFeedback("");
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="team-walk-review">
      {rejecting ? (
        <>
          <textarea
            value={feedback}
            onChange={(e) => setFeedback(e.target.value)}
            placeholder={t("agents.walk.feedbackPlaceholder")}
            rows={3}
            disabled={busy}
          />
          <div className="team-walk-buttons">
            <button type="button" className="cancel-btn" disabled={busy} onClick={() => void run("reject")}>
              {busy ? "…" : feedback.trim() ? t("agents.walk.confirmRejectFeedback") : t("agents.walk.confirmReject")}
            </button>
            <button type="button" disabled={busy} onClick={() => setRejecting(false)}>
              {t("agents.walk.keepHolding")}
            </button>
          </div>
        </>
      ) : (
        <div className="team-walk-buttons">
          <button type="button" className="resume-btn" disabled={busy} onClick={() => void run("approve")}>
            {busy ? "…" : t("agents.walk.approve")}
          </button>
          <button type="button" className="cancel-btn" disabled={busy} onClick={() => setRejecting(true)}>
            {t("agents.walk.reject")}
          </button>
        </div>
      )}
      {err && <div className="err">{err}</div>}
    </div>
  );
}

function PausePanel({
  interrupts,
  onResolve,
}: {
  interrupts: InterruptRow[];
  onResolve: WalkActions["resolvePause"];
}) {
  const t = useAgentsT();
  if (interrupts.length === 0) return null;
  return (
    <section className="team-walk-section team-walk-pauses">
      <h3>{t("agents.walk.waitingOnYou")}</h3>
      {interrupts.map((ir) => {
        const pause = parseBreakpointPause(ir.question);
        return (
          <div key={ir.interrupt_id} className="team-walk-pause">
            {pause ? (
              <p>
                {t.rich("agents.walk.pausedBefore", {
                  state: <code>{pause.state}</code>,
                  pending: pause.pending,
                  size: pause.waveSize,
                })}
              </p>
            ) : null}
            <pre className="team-walk-question">{ir.question}</pre>
            {pause ? (
              <PauseControls interruptId={ir.interrupt_id} pending={pause.pending} onResolve={onResolve} />
            ) : (
              <p className="team-walk-muted">
                {t.rich("agents.walk.answerIn", { link: <Link to="/interrupts">{t("agents.walk.inbox")}</Link> })}
              </p>
            )}
          </div>
        );
      })}
    </section>
  );
}

function PauseControls({
  interruptId,
  pending,
  onResolve,
}: {
  interruptId: string;
  pending: number;
  onResolve: WalkActions["resolvePause"];
}) {
  const t = useAgentsT();
  const [n, setN] = useState("1");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const answer = async (a: string) => {
    setBusy(true);
    setErr(null);
    try {
      await onResolve(interruptId, a);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  const count = Number(n);
  const countOk = Number.isInteger(count) && count >= 1;
  return (
    <div className="team-walk-buttons">
      <button type="button" className="resume-btn" disabled={busy} onClick={() => void answer("continue")}>
        {t("agents.walk.continue", { pending })}
      </button>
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
      <button type="button" disabled={busy || !countOk} onClick={() => void answer(`release:${count}`)}>
        {t("agents.walk.release", { n: countOk ? count : "n" })}
      </button>
      <ConfirmButton
        label={t("agents.walk.abort")}
        confirmLabel={t("agents.walk.confirmAbort")}
        keepLabel={t("agents.walk.keepPaused")}
        onConfirm={() => answer("abort")}
        disabled={busy}
      />
      {err && <div className="err">{err}</div>}
    </div>
  );
}

function BreakpointsEditor({
  state,
  onSave,
}: {
  state: BreakpointsState;
  onSave: WalkActions["saveBreakpoints"];
}) {
  const t = useAgentsT();
  const armed = state.kind === "ready" ? (state.data.armed ?? []).join(", ") : "";
  const ttl = state.kind === "ready" ? String(state.data.review_ttl_seconds) : "0";
  const [text, setText] = useState(armed);
  const [ttlText, setTTLText] = useState(ttl);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  // Re-seed the fields from what the server reports (first load, after a save).
  useEffect(() => {
    setText(armed);
    setTTLText(ttl);
  }, [armed, ttl]);

  if (state.kind === "loading") return null;
  if (state.kind === "unavailable") {
    return (
      <section className="team-walk-section">
        <h3>{t("agents.walk.breakpoints")}</h3>
        <p className="team-walk-muted">{state.reason}</p>
      </section>
    );
  }
  const save = async () => {
    const parsed = parseReviewTTL(ttlText, walkMessages(t));
    if (!parsed.ok) {
      setErr(parsed.error);
      return;
    }
    setBusy(true);
    setErr(null);
    try {
      await onSave(parseBreakpointList(text), parsed.seconds);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  const dirty = text !== armed || ttlText !== ttl;
  return (
    <section className="team-walk-section">
      <h3>{t("agents.walk.breakpoints")}</h3>
      <p className="team-walk-muted">
        {t.rich("agents.walk.bpHelp", { state: <code>{/* i18n-allow: breakpoint syntax */}&lt;state&gt;</code>, review: <code>{/* i18n-allow: breakpoint syntax */}&lt;state&gt;:review</code> })}
      </p>
      <div className="team-walk-bp">
        <input
          type="text"
          value={text}
          onChange={(e) => setText(e.target.value)}
          placeholder={t("agents.walk.bpPlaceholder")}
          disabled={busy}
          aria-label={t("agents.walk.bpAria")}
        />
        <label>
          {t("agents.walk.reviewDeadline")}{" "}
          <input
            type="text"
            inputMode="numeric"
            value={ttlText}
            onChange={(e) => setTTLText(e.target.value)}
            disabled={busy}
            className="team-walk-n"
          />
        </label>
        <button type="button" disabled={busy || !dirty} onClick={() => void save()}>
          {busy ? t("agents.walk.saving") : t("agents.walk.save")}
        </button>
      </div>
      {err && <div className="err">{err}</div>}
    </section>
  );
}

// ConfirmButton is the two-step confirm the run detail panes use (see
// DraftPanel's discard): the first click asks, the second acts.
function ConfirmButton({
  label,
  confirmLabel,
  keepLabel,
  onConfirm,
  disabled,
}: {
  label: string;
  confirmLabel: string;
  keepLabel: string;
  onConfirm: () => Promise<void>;
  disabled?: boolean;
}) {
  const [asking, setAsking] = useState(false);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  if (!asking) {
    return (
      <button type="button" className="cancel-btn" disabled={disabled} onClick={() => setAsking(true)}>
        {label}
      </button>
    );
  }
  return (
    <span className="team-walk-confirm">
      <button
        type="button"
        className="cancel-btn"
        disabled={busy || disabled}
        onClick={async () => {
          setBusy(true);
          setErr(null);
          try {
            await onConfirm();
            setAsking(false);
          } catch (e) {
            setErr(e instanceof Error ? e.message : String(e));
          } finally {
            setBusy(false);
          }
        }}
      >
        {busy ? "…" : confirmLabel}
      </button>
      <button type="button" disabled={busy} onClick={() => setAsking(false)}>
        {keepLabel}
      </button>
      {err && <span className="err">{err}</span>}
    </span>
  );
}


