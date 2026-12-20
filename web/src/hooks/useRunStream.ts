import { useCallback, useEffect, useRef, useState } from "react";
import { dropEchoedSteer, newEchoes, type Echoes } from "../lib/operatorEcho";
import { errorFrameStatus } from "../lib/runEnd";
import {
  cancelAgent,
  compactRun,
  continueSession,
  resolveInterrupt,
  sendRunInput,
  startConfiguredRun,
  startRun,
  streamRunByID,
  sseEventToTranscript,
  userEchoTranscript,
  type EventPayload,
  type StartRunRequest,
  type TranscriptEvent,
} from "../api";

// LiveUsage is the latest per-turn token accounting the run reported,
// used to render the context gauge. Mirrors EventPayload.usage.
export type LiveUsage = NonNullable<EventPayload["usage"]>;

// PendingInterrupt is the inline-prompt shape the terminal renders when the
// running agent raises an Interruption question (the `interruption_pending`
// SSE event). Answering it resolves the interrupt and the SAME stream resumes.
export interface PendingInterrupt {
  interruptId: string;
  question: string;
  options?: string[];
  // allowOther: with options, an answer of the person's own is accepted too.
  allowOther?: boolean;
  // recommended: how much the agent recommends each option (RFC IQ).
  recommended?: Record<string, number>;
  context?: string;
  priority?: string;
  expiresAt?: string;
}

// useRunStream owns one live run's stream lifecycle: it POSTs /v1/runs (or
// a continuation), reduces the SSE frames into the TranscriptEvent[] shape
// TerminalTranscript renders, captures the run's agent_id/session_id/run_id
// from the side-channel frames, and tracks status. Shared by the single
// run pane and each ensemble cell so the reducer logic lives in one place.
//
// The `session`/`agent` frames are handled out-of-band (id capture); every
// other frame is a providers.Event pushed to the transcript. Stream EOF
// (the startRun promise resolving) finalizes a still-"running" status to
// "completed"; a `done`/`error` frame sets it first.

export type RunStatus =
  | "idle"
  | "running"
  | "completed"
  | "failed"
  | "cancelled";

export interface UseRunStream {
  events: TranscriptEvent[];
  status: RunStatus;
  agentId: string;
  sessionId: string;
  runId: string;
  error: string | null;
  // pendingInterrupt is set while the running agent is blocked on an
  // Interruption question; answerInterrupt resolves it inline and the stream
  // resumes. null when nothing is pending.
  pendingInterrupt: PendingInterrupt | null;
  answerInterrupt: (answer: string) => void;
  // awaitingInput is true while a persistent INTERACTIVE run is parked at
  // end_turn waiting for the operator's next instruction (the agent is idle).
  awaitingInput: boolean;
  // lastUsage is the most recent per-turn token accounting (input/output/
  // cache tokens + the model's max context window), used to render the
  // context-size gauge. null until the first usage event arrives.
  lastUsage: LiveUsage | null;
  start: (req: StartRunRequest) => void;
  // startDraft STARTS a configured run (a draft) and streams it exactly as
  // start streams a new one. `prompt` is the draft's prompt, echoed into the
  // transcript the way start echoes the typed one (the persisted prompt is
  // not on the live tail); "" when the draft's prompt is not a plain text.
  startDraft: (runId: string, prompt: string) => void;
  // attach RE-CONNECTS to an already-running (or finished) run by id —
  // the operator returns to a detached interactive run from the runs list.
  // Replays the run's transcript then live-tails; the terminal prompt /
  // steering / cancel all work against the re-attached run.
  attach: (runId: string) => void;
  sendMessage: (prompt: string) => void;
  // send routes by state: while the run is running it STEERS the live run
  // (POST /input — also resumes a parked interactive run); otherwise it
  // CONTINUES the session as a fresh turn. The single terminal-prompt entry.
  send: (text: string) => void;
  cancel: () => void;
  // compact summarizes the conversation and continues from the summary, freeing
  // context. Valid only at a safe boundary (parked / terminal).
  compact: () => void;
  reset: () => void;
}

export function useRunStream(): UseRunStream {
  const [events, setEvents] = useState<TranscriptEvent[]>([]);
  const [status, setStatus] = useState<RunStatus>("idle");
  const [agentId, setAgentId] = useState("");
  const [sessionId, setSessionId] = useState("");
  const [runId, setRunId] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [pendingInterrupt, setPendingInterrupt] = useState<PendingInterrupt | null>(null);
  const [awaitingInput, setAwaitingInput] = useState(false);
  const [lastUsage, setLastUsage] = useState<LiveUsage | null>(null);

  const seqRef = useRef(0);
  const ctrlRef = useRef<AbortController | null>(null);
  // runId mirror so answerInterrupt resolves against the live run_id without a
  // stale-closure race (the click happens after the `agent` frame set it).
  const runIdRef = useRef("");
  // echoedRef holds operator-turn texts this client already rendered
  // optimistically: each steer, and each prompt that started or continued a
  // run. The server's own copy of one — a live `steer` frame (source="api") as
  // a running run drains a steer, or a replay (source="replay") — is dropped
  // against these echoes so nothing renders twice (dropEchoedSteer). A COLD
  // re-attach (another device) has none, so every replay renders.
  const echoedRef = useRef<Echoes>(newEchoes());

  // Abort the in-flight stream on unmount so a navigated-away run doesn't
  // keep a dangling reader. (Does not cancel the run server-side — that's
  // an explicit cancel() via the button.)
  useEffect(() => () => ctrlRef.current?.abort(), []);

  const onFrame = useCallback((f: { event: string; data: string }) => {
    let parsed: Record<string, unknown>;
    try {
      parsed = JSON.parse(f.data);
    } catch {
      return; // skip a malformed frame rather than break the stream
    }
    if (f.event === "session") {
      const sid = typeof parsed.text === "string" ? parsed.text : "";
      if (sid) setSessionId(sid);
      return;
    }
    if (f.event === "agent") {
      if (typeof parsed.agent_id === "string") setAgentId(parsed.agent_id);
      if (typeof parsed.run_id === "string") {
        setRunId(parsed.run_id);
        runIdRef.current = parsed.run_id;
      }
      if (typeof parsed.session_id === "string" && parsed.session_id)
        setSessionId(parsed.session_id);
      return;
    }
    const ev = parsed as unknown as EventPayload;
    // The server's copy of an operator message we already echoed — a live
    // steer as the run drains it, or a re-attach replay — is dropped, so each
    // message shows once. A cold re-attach echoed nothing and drops nothing.
    if (dropEchoedSteer(echoedRef.current, ev)) return;
    if (ev.type === "done") {
      setStatus("completed");
      setPendingInterrupt(null);
    }
    if (ev.type === "error") {
      setStatus(errorFrameStatus(ev));
      if (typeof ev.error === "string") setError(ev.error);
      setPendingInterrupt(null);
    }
    // The agent raised an Interruption question and is now blocked; surface it
    // as an inline prompt. The event is also pushed to the transcript below so
    // it stays in the scrollback.
    if (ev.type === "interruption_pending" && ev.interruption?.interrupt_id) {
      const i = ev.interruption;
      setPendingInterrupt({
        interruptId: i.interrupt_id,
        question: i.question ?? "",
        options: i.options,
        allowOther: i.allow_other,
        recommended: i.recommended,
        context: i.context,
        priority: i.priority,
        expiresAt: i.expires_at,
      });
    }
    // awaiting_input ⇒ a persistent interactive run parked (idle); any other
    // event ⇒ the agent is active again, so clear the idle flag. queued /
    // admitted report the run's admission, not conversation activity, so they
    // leave the flag as it was.
    if (ev.type !== "queued" && ev.type !== "admitted") {
      setAwaitingInput(ev.type === "awaiting_input");
    }
    // Track the latest usage for the context gauge.
    if (ev.type === "usage" && ev.usage) setLastUsage(ev.usage);
    setEvents((prev) => [...prev, sseEventToTranscript(seqRef.current++, ev)]);
  }, []);

  const answerInterrupt = useCallback(
    (answer: string) => {
      const rid = runIdRef.current;
      const cur = pendingInterrupt;
      if (!rid || !cur) return;
      // Optimistically clear the prompt; the agent wakes and the same stream
      // resumes. Surface a failure (e.g. already resolved / expired) in the
      // error banner.
      setPendingInterrupt(null);
      void resolveInterrupt(rid, cur.interruptId, answer).catch((e) => {
        setError(e instanceof Error ? e.message : String(e));
      });
    },
    [pendingInterrupt],
  );

  const runStream = useCallback(
    (promise: Promise<void>) => {
      promise
        .then(() => {
          // EOF — if no done/error frame moved us off "running", treat the
          // stream close as completion.
          setStatus((s) => (s === "running" ? "completed" : s));
        })
        .catch((e) => {
          // AbortError = we tore down the reader (cancel/unmount); not a
          // failure to surface.
          if (e instanceof DOMException && e.name === "AbortError") return;
          setStatus("failed");
          setError(e instanceof Error ? e.message : String(e));
        });
    },
    [],
  );

  const start = useCallback(
    (req: StartRunRequest) => {
      ctrlRef.current?.abort();
      const ctrl = new AbortController();
      ctrlRef.current = ctrl;
      seqRef.current = 0;
      // Seed the transcript with the operator's own prompt — the persisted
      // user_input event is filtered from the live SSE tail, so this is the
      // only way they see what they typed live.
      const prompt = req.prompt.trim();
      echoedRef.current = { steers: [], prompts: prompt ? [prompt] : [] };
      setEvents(prompt ? [userEchoTranscript(seqRef.current++, prompt)] : []);
      setAgentId(req.agent_id ?? "");
      setSessionId("");
      setRunId("");
      runIdRef.current = "";
      setError(null);
      setPendingInterrupt(null);
      setAwaitingInput(false);
      setLastUsage(null);
      setStatus("running");
      runStream(startRun(req, { onFrame, signal: ctrl.signal }));
    },
    [onFrame, runStream],
  );

  const startDraft = useCallback(
    (rid: string, prompt: string) => {
      if (!rid) return;
      ctrlRef.current?.abort();
      const ctrl = new AbortController();
      ctrlRef.current = ctrl;
      seqRef.current = 0;
      const text = prompt.trim();
      echoedRef.current = { steers: [], prompts: text ? [text] : [] };
      setEvents(text ? [userEchoTranscript(seqRef.current++, text)] : []);
      setAgentId("");
      setSessionId("");
      setRunId(rid);
      runIdRef.current = rid;
      setError(null);
      setPendingInterrupt(null);
      setAwaitingInput(false);
      setLastUsage(null);
      setStatus("running");
      runStream(startConfiguredRun(rid, { onFrame, signal: ctrl.signal }));
    },
    [onFrame, runStream],
  );

  const attach = useCallback(
    (rid: string) => {
      if (!rid) return;
      ctrlRef.current?.abort();
      const ctrl = new AbortController();
      ctrlRef.current = ctrl;
      // Replay from seq 0: the re-attach stream carries the whole run — both
      // the agent's turns AND the operator's (RFC AI replays user_input rows as
      // `steer` frames), so a returning operator (even on another device) sees
      // the full conversation. No echoes to de-dupe against on a cold attach.
      echoedRef.current = newEchoes();
      seqRef.current = 0;
      setEvents([]);
      setAgentId("");
      setSessionId("");
      setRunId(rid);
      runIdRef.current = rid;
      setError(null);
      setPendingInterrupt(null);
      setAwaitingInput(false);
      setLastUsage(null);
      setStatus("running");
      runStream(streamRunByID(rid, 0, { onFrame, signal: ctrl.signal }));
    },
    [onFrame, runStream],
  );

  const sendMessage = useCallback(
    (prompt: string) => {
      if (!sessionId) return;
      ctrlRef.current?.abort(); // tear down any prior reader before the new turn
      const ctrl = new AbortController();
      ctrlRef.current = ctrl;
      setError(null);
      setPendingInterrupt(null);
      setAwaitingInput(false);
      setStatus("running");
      // Echo the operator's continuation message. Appends — sendMessage doesn't
      // reset the transcript. Queue it for replay-dedupe (RFC AI).
      echoedRef.current.prompts.push(prompt);
      setEvents((prev) => [
        ...prev,
        userEchoTranscript(seqRef.current++, prompt),
      ]);
      runStream(
        continueSession(sessionId, prompt, { onFrame, signal: ctrl.signal }),
      );
    },
    [sessionId, onFrame, runStream],
  );

  // send is the single terminal-prompt entry. While the run is live it STEERS
  // it (POST /input — appended mid-turn, or resumes a parked interactive run);
  // otherwise it CONTINUES the session as a fresh turn. Steering does NOT tear
  // down the open SSE reader — the same stream carries the response.
  const send = useCallback(
    (text: string) => {
      const t = text.trim();
      if (!t) return;
      // A PARKED run is steered, whatever `status` says. A run that reached
      // awaiting_input is alive and waiting for exactly this message; sending it
      // as a continuation instead starts a second run on the session and leaves
      // the parked one holding its slot. That is what happened when a stateful
      // run's per-turn `done` flipped status to completed mid-conversation.
      if (status === "running" || awaitingInput) {
        const rid = runIdRef.current;
        if (!rid) return;
        setAwaitingInput(false); // optimistic; the resumed activity will stream
        // Echo the steer text immediately, and queue it so the server's
        // replayed `steer` frame (source="replay", RFC AI) de-dupes against it
        // instead of double-rendering.
        echoedRef.current.steers.push(t);
        setEvents((prev) => [
          ...prev,
          userEchoTranscript(seqRef.current++, t),
        ]);
        void sendRunInput(rid, t).catch((e) =>
          setError(e instanceof Error ? e.message : String(e)),
        );
        return;
      }
      sendMessage(t);
    },
    [status, awaitingInput, sendMessage],
  );

  const cancel = useCallback(() => {
    if (agentId) {
      void cancelAgent(agentId, "cancelled from UI").catch(() => {
        // best-effort; the abort below tears down the local reader anyway
      });
    }
    ctrlRef.current?.abort();
    setStatus((s) => (s === "running" ? "cancelled" : s));
  }, [agentId]);

  // compact summarizes the run's conversation and continues from the summary.
  // Best-effort; only valid at a safe boundary (the LiveRunPane button gates
  // this), the server returns 409 mid-turn. The resulting context_compaction
  // event arrives on the live stream and renders in the transcript.
  const compact = useCallback(() => {
    if (!runId) return;
    void compactRun(runId).catch((e) => {
      setError(e instanceof Error ? e.message : String(e));
    });
  }, [runId]);

  const reset = useCallback(() => {
    ctrlRef.current?.abort();
    echoedRef.current = newEchoes();
    seqRef.current = 0;
    setEvents([]);
    setAgentId("");
    setSessionId("");
    setRunId("");
    runIdRef.current = "";
    setError(null);
    setPendingInterrupt(null);
    setAwaitingInput(false);
    setLastUsage(null);
    setStatus("idle");
  }, []);

  return {
    events,
    status,
    agentId,
    sessionId,
    runId,
    error,
    pendingInterrupt,
    answerInterrupt,
    awaitingInput,
    lastUsage,
    start,
    startDraft,
    attach,
    send,
    sendMessage,
    cancel,
    compact,
    reset,
  };
}
