import { useCallback, useEffect, useRef, useState, type FormEvent } from "react";
import { type LibraryEntry, listLibraryAgents } from "../api";
import { usePrincipal } from "./Layout";
import { useRunStream } from "../hooks/useRunStream";
import LiveRunPane from "./LiveRunPane";
import { useKnowledgeT } from "../i18n/knowledge";

// AgentAssistantPanel is a page's assistant: an interactive run of one agent that
// the operator talks to beside what the page shows. It reuses useRunStream +
// LiveRunPane wholesale. DocumentAssistantPanel (doc/manager on a document) and
// the taxonomy studio (kb/taxonomy-studio on a draft) are its two hosts.
//
// Lifecycle: lazy — the interactive run is spawned on the FIRST instruction
// (token-responsible: opening the page doesn't start a run). Each instruction is
// prefixed with the host's `[context]` block, built at send time so it carries
// the page's live state; `first` tells the builder whether this is the run's
// opening turn, where a host may send more. The run's user_id is the principal's
// subject. onChanged fires at each turn boundary (the run parks for input) so the
// host can reload; onStopped fires when the run reaches a terminal state.

export interface AgentAssistantPanelProps {
  /** The agent the run starts. */
  agent: string;
  /** The bundle that registers the agent, named in the hint when it is missing. */
  bundle: string;
  /** The `[context]…[/context]` block for a turn ("" for none). Read at send
   *  time, so it always reflects the page's current state. */
  buildContext: (first: boolean) => string;
  /** Non-secret run metadata, read when the run starts. */
  metadata?: () => Record<string, string>;
  /** The input's placeholder once the agent is known to exist. */
  placeholder: string;
  onChanged: () => void;
  /** Called when the run stops (completed/cancelled/failed); `error` is set
   *  only on failure, so it isn't lost when the host closes the panel. */
  onStopped?: (error?: string) => void;
}

export default function AgentAssistantPanel({
  agent,
  bundle,
  buildContext,
  metadata,
  placeholder,
  onChanged,
  onStopped,
}: AgentAssistantPanelProps) {
  const tr = useKnowledgeT();
  const principal = usePrincipal();
  const run = useRunStream();
  const [available, setAvailable] = useState<boolean | null>(null); // null = checking
  const [started, setStarted] = useState(false);
  const [draft, setDraft] = useState("");

  // The host's builders through refs, so a send uses the latest page state even
  // when the host passes a fresh closure each render.
  const contextRef = useRef(buildContext);
  const metadataRef = useRef(metadata);
  useEffect(() => {
    contextRef.current = buildContext;
    metadataRef.current = metadata;
  }, [buildContext, metadata]);

  // Graceful degrade: confirm the agent is registered.
  useEffect(() => {
    let cancelled = false;
    listLibraryAgents()
      .then((r) => {
        if (cancelled) return;
        const ok = (r.entries ?? []).some((e: LibraryEntry) => e.name === agent && (e.in_static || e.in_substrate));
        setAvailable(ok);
      })
      .catch(() => !cancelled && setAvailable(false));
    return () => {
      cancelled = true;
    };
  }, [agent]);

  const withContext = useCallback((first: boolean, text: string) => {
    const ctx = contextRef.current(first);
    return ctx ? `${ctx}\n\n${text}` : text;
  }, []);

  const send = useCallback(
    (text: string) => {
      const t = text.trim();
      if (!t) return;
      if (!started) {
        run.start({
          agent,
          prompt: withContext(true, t),
          user_id: principal?.subject || undefined,
          interactive: true,
          metadata: metadataRef.current?.(),
        });
        setStarted(true);
      } else {
        run.send(withContext(false, t));
      }
    },
    [started, run, agent, withContext, principal],
  );

  // Refresh the host when the agent parks awaiting input (a turn finished).
  // Edge-triggered so it fires once per turn.
  const prevAwait = useRef(false);
  useEffect(() => {
    if (run.awaitingInput && !prevAwait.current) onChanged();
    prevAwait.current = run.awaitingInput;
  }, [run.awaitingInput, onChanged]);

  // When the run STOPS (completed / cancelled / failed — i.e. no longer running
  // or parked), refresh once more and tell the host. Edge-triggered + gated on
  // `started` so the initial idle state doesn't trigger it.
  const prevTerminal = useRef(false);
  useEffect(() => {
    const terminal = run.status === "completed" || run.status === "cancelled" || run.status === "failed";
    if (started && terminal && !prevTerminal.current) {
      onChanged();
      onStopped?.(run.status === "failed" ? run.error || tr("knowledge.assistant.failed") : undefined);
    }
    prevTerminal.current = terminal;
  }, [run.status, run.error, started, onChanged, onStopped, tr]);

  if (available === false) {
    return (
      <div className="doc-assistant doc-assistant-hint">
        <p>
          {tr.rich("knowledge.assistant.missing", {
            agent: <code>{agent}</code>,
            bundle: <code>{bundle}</code>,
          })}
        </p>
      </div>
    );
  }

  if (started) {
    return (
      <div className="doc-assistant">
        <LiveRunPane
          events={run.events}
          status={run.status}
          agentId={run.agentId}
          sessionId={run.sessionId}
          runId={run.runId}
          error={run.error}
          onCancel={run.cancel}
          onSend={send}
          awaitingInput={run.awaitingInput}
          lastUsage={run.lastUsage}
          pendingInterrupt={run.pendingInterrupt}
          onAnswerInterrupt={run.answerInterrupt}
          compact
        />
      </div>
    );
  }

  const submit = (e: FormEvent) => {
    e.preventDefault();
    send(draft);
    setDraft("");
  };
  return (
    <div className="doc-assistant">
      <form className="doc-assistant-start" onSubmit={submit}>
        <textarea
          className="doc-assistant-input"
          rows={2}
          value={draft}
          placeholder={available === null ? tr("knowledge.assistant.checking") : placeholder}
          disabled={available !== true}
          onChange={(e) => setDraft(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === "Enter" && !e.shiftKey) {
              e.preventDefault();
              send(draft);
              setDraft("");
            }
          }}
        />
        <button type="submit" className="primary" disabled={available !== true || !draft.trim()}>
          {tr("knowledge.assistant.send")}
        </button>
      </form>
    </div>
  );
}
