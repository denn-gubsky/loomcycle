import { useEffect, useRef, useState } from "react";
import { Link, useSearchParams } from "react-router-dom";
import { createConfiguredRun, getAgent, listLibraryAgents, type ConfiguredRun, type StartRunRequest } from "../api";
import { draftPromptText } from "../lib/draft";
import { useRunsUserId } from "../components/Layout";
import { useRunStream } from "../hooks/useRunStream";
import { useInteractiveSessions } from "../hooks/useInteractiveSessions";
import RunForm from "../components/RunForm";
import LiveRunPane from "../components/LiveRunPane";
import InteractiveSessionsPanel from "../components/InteractiveSessionsPanel";
import FanOutForm from "../components/FanOutForm";
import EnsembleDashboard from "../components/EnsembleDashboard";
import OrchestratorView from "../components/OrchestratorView";
import Splitter from "../components/Splitter";
import { CollapseButton, PaneRail, usePersistedFlag } from "../components/console/parts";
import { useRunsT } from "../i18n/runs";

// RunView is the manual run launcher with three modes:
//   single       — one agent, one prompt, live transcript + multi-turn
//   fanout       — N independent top-level runs in a live grid
//   orchestrator — one parent agent that parallel_spawns a live child tree
type Tab = "single" | "fanout" | "orchestrator";

// Persisted collapse state for the Single-tab left column (sessions + form),
// so the operator's "give the terminal full width" choice survives navigation.
const FORM_COL_COLLAPSE_KEY = "loomcycle.run.form-col.collapsed";

export default function RunView() {
  const t = useRunsT();
  const defaultUserId = useRunsUserId();
  const [agents, setAgents] = useState<string[]>([]);
  // Each agent's starting context window, from the same library listing —
  // lets the live pane draw its gauge's ceiling before the first model call.
  const [windows, setWindows] = useState<Record<string, number>>({});
  const [agentsErr, setAgentsErr] = useState<string | null>(null);
  const [tab, setTab] = useState<Tab>("single");

  useEffect(() => {
    let cancelled = false;
    listLibraryAgents()
      .then((r) => {
        if (cancelled) return;
        const entries = r.entries ?? [];
        setAgents(entries.map((e) => e.name).sort());
        setWindows(
          Object.fromEntries(
            entries.filter((e) => (e.context_window ?? 0) > 0).map((e) => [e.name, e.context_window!]),
          ),
        );
      })
      .catch((e) => {
        if (!cancelled) setAgentsErr(e instanceof Error ? e.message : String(e));
      });
    return () => {
      cancelled = true;
    };
  }, []);

  return (
    <div className="console-page run-view">
      <div className="console-title">
        <h2>{t("runs.view.title")}</h2>
        <div className="console-segmented" role="group" aria-label={t("runs.view.mode")}>
          {(
            [
              ["single", t("runs.view.mode.single"), t("runs.view.mode.single.title")],
              ["fanout", t("runs.view.mode.fanout"), t("runs.view.mode.fanout.title")],
              ["orchestrator", t("runs.view.mode.orchestrator"), t("runs.view.mode.orchestrator.title")],
            ] as const
          ).map(([id, label, title]) => (
            <button
              key={id}
              type="button"
              className={tab === id ? "active" : undefined}
              aria-pressed={tab === id}
              title={title}
              onClick={() => setTab(id)}
            >
              {label}
            </button>
          ))}
        </div>
      </div>
      {agentsErr && <div className="settings-error">{t("runs.view.agentsError", { error: agentsErr })}</div>}

      {tab === "single" && <SingleRunTab agents={agents} windows={windows} defaultUserId={defaultUserId} />}
      {tab === "fanout" && (
        <div className="console-pane run-mode-pane">
          <FanOutTab agents={agents} defaultUserId={defaultUserId} />
        </div>
      )}
      {tab === "orchestrator" && (
        <div className="console-pane run-mode-pane">
          <OrchestratorView agents={agents} defaultUserId={defaultUserId} />
        </div>
      )}
    </div>
  );
}

function SingleRunTab({
  agents,
  windows,
  defaultUserId,
}: {
  agents: string[];
  windows: Record<string, number>;
  defaultUserId: string;
}) {
  const t = useRunsT();
  const run = useRunStream();
  // The agent this tab last started from the form, for its known context
  // window. A re-attached or draft run names no agent up front; its gauge
  // waits for the run's own report.
  const [startedAgent, setStartedAgent] = useState("");
  const sessions = useInteractiveSessions(defaultUserId);
  // Collapse the whole left column to a thin strip so the live terminal can
  // use the full width during a run. Persisted so it survives navigation.
  const [colCollapsed, setColCollapsed] = usePersistedFlag(FORM_COL_COLLAPSE_KEY);
  const [searchParams, setSearchParams] = useSearchParams();
  // `?attach=<run_id>` re-attaches to a detached interactive run (the operator
  // returned from the runs list). Attach once on mount, then drop the param so
  // a manual reset/new-run isn't re-hijacked by a stale URL.
  const attachRunId = searchParams.get("attach");
  // `?agent=&prompt=` stage a run for the operator to review and send. Read ONCE into
  // the form's initial state (below) rather than watched: re-applying them would fight
  // the operator's own edits every render.
  const stagedAgent = searchParams.get("agent") ?? "";
  const stagedPrompt = searchParams.get("prompt") ?? "";
  const attachedRef = useRef<string | null>(null);
  useEffect(() => {
    if (attachRunId && attachedRef.current !== attachRunId) {
      attachedRef.current = attachRunId;
      setStartedAgent("");
      run.attach(attachRunId);
      const next = new URLSearchParams(searchParams);
      next.delete("attach");
      setSearchParams(next, { replace: true });
    }
  }, [attachRunId, run, searchParams, setSearchParams]);

  // `?start_draft=<run_id>&draft_agent=<agent_id>` STARTS a configured run (the
  // runs list's Start button). Same once-then-drop handling as `?attach=`, so
  // a reload never starts it twice. The draft's prompt is read first only to
  // echo it into the transcript, as a typed prompt is.
  const startDraftId = searchParams.get("start_draft");
  const startDraftAgent = searchParams.get("draft_agent") ?? "";
  const startedDraftRef = useRef<string | null>(null);
  useEffect(() => {
    if (!startDraftId || startedDraftRef.current === startDraftId) return;
    startedDraftRef.current = startDraftId;
    const next = new URLSearchParams(searchParams);
    next.delete("start_draft");
    next.delete("draft_agent");
    setSearchParams(next, { replace: true });
    setStartedAgent("");
    const go = (prompt: string) => run.startDraft(startDraftId, prompt);
    if (!startDraftAgent) {
      go("");
      return;
    }
    getAgent(startDraftAgent)
      .then((a) => go(draftPromptText(a.draft) ?? ""))
      .catch(() => go(""));
  }, [startDraftId, startDraftAgent, run, searchParams, setSearchParams]);

  const [savingDraft, setSavingDraft] = useState(false);
  const [savedDraft, setSavedDraft] = useState<ConfiguredRun | null>(null);
  const [draftErr, setDraftErr] = useState<string | null>(null);
  const saveDraft = (req: StartRunRequest) => {
    setSavingDraft(true);
    setDraftErr(null);
    setSavedDraft(null);
    createConfiguredRun(req)
      .then(setSavedDraft)
      .catch((e) => setDraftErr(e instanceof Error ? e.message : String(e)))
      .finally(() => setSavingDraft(false));
  };

  return (
    <Splitter
      className="console-split run-view-split"
      defaultLeftWidth={380}
      minLeftWidth={300}
      minRightWidth={420}
      storageKey="loomcycle.split.run"
      hideLeft={colCollapsed}
      onHandleDoubleClick={() => setColCollapsed(true)}
      leftRail={<PaneRail label={t("runs.view.formRail")} onExpand={() => setColCollapsed(false)} />}
    >
      <div className="console-pane run-form-pane">
        <div className="console-toolbar">
          <span className="console-tree-count">{t("runs.view.singleRun")}</span>
          <div className="console-toolbar-actions">
            <CollapseButton label={t("runs.view.collapseForm")} onClick={() => setColCollapsed(true)} />
          </div>
        </div>
        <div className="console-detail-body run-form-body">
          <InteractiveSessionsPanel
            userId={defaultUserId}
            sessions={sessions}
            currentRunId={run.runId}
            onOpen={(rid) => {
              setStartedAgent("");
              run.attach(rid);
            }}
          />
          <div className="console-section-label">{t("runs.view.startRun")}</div>
          <RunForm
            agents={agents}
            defaultUserId={defaultUserId}
            submitting={run.status === "running"}
            onSubmit={(req) => {
              setStartedAgent(req.agent);
              run.start(req);
            }}
            defaultAgent={stagedAgent}
            defaultPrompt={stagedPrompt}
            onSaveDraft={saveDraft}
            savingDraft={savingDraft}
          />
          {savedDraft && (
            <div className="settings-flash">
              {t("runs.view.draftSaved")}{" "}
              <Link to={`/agents?agent=${encodeURIComponent(savedDraft.agent_id)}`}>{t("runs.view.draftReview")}</Link>
            </div>
          )}
          {draftErr && <div className="settings-error">{t("runs.view.draftError", { error: draftErr })}</div>}
        </div>
      </div>
      <div className="console-pane run-live-pane">
        <LiveRunPane
          events={run.events}
          status={run.status}
          agentId={run.agentId}
          sessionId={run.sessionId}
          runId={run.runId}
          error={run.error}
          onCancel={run.cancel}
          onSend={run.send}
          onCompact={run.compact}
          awaitingInput={run.awaitingInput}
          lastUsage={run.lastUsage}
          pendingInterrupt={run.pendingInterrupt}
          onAnswerInterrupt={run.answerInterrupt}
          contextWindow={startedAgent ? windows[startedAgent] : undefined}
        />
      </div>
    </Splitter>
  );
}

function FanOutTab({
  agents,
  defaultUserId,
}: {
  agents: string[];
  defaultUserId: string;
}) {
  const t = useRunsT();
  const [batch, setBatch] = useState<StartRunRequest[] | null>(null);
  const [batchKey, setBatchKey] = useState(0);

  return (
    <div className="fanout-tab">
      {batch === null ? (
        <FanOutForm
          agents={agents}
          defaultUserId={defaultUserId}
          disabled={false}
          onLaunch={(reqs) => {
            setBatch(reqs);
            setBatchKey((k) => k + 1);
          }}
        />
      ) : (
        <>
          <div className="fanout-running-bar">
            <span>{t("runs.view.launched", { count: batch.length })}</span>
            <button type="button" className="console-btn" onClick={() => setBatch(null)}>
              {t("runs.view.newBatch")}
            </button>
          </div>
          <EnsembleDashboard key={batchKey} specs={batch} />
        </>
      )}
    </div>
  );
}
