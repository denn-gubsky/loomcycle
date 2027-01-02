import { useEffect, useMemo, useRef, useState } from "react";
import { formattersFor } from "@loomcycle/i18n/catalog";
import type {
  EventPayload,
  HookDecisionEventInfo,
  SystemPromptPayload,
  TranscriptEvent,
} from "../api";
import { withoutVoidedAttempts } from "../lib/attempts";
import { appCallDetail, appCallGroupLine, appCallsOf, groupAppCalls, limitWhen, limitWho } from "../lib/appCall";
import { fileCapturedLine } from "../lib/fileCaptured";
import { InboxDownloadButton } from "./InboxDownloadButton";
import { VolumeDownloadButton } from "./VolumeDownloadButton";
import { fileStoredLine, volumeDownloadPath } from "../lib/fileStored";
import { transcriptionDetail, transcriptionLine } from "../lib/transcription";
import { toolResultId } from "../lib/toolSettlement";
import { promptSegments } from "../lib/transcriptPayload";
import { englishRunsT, type RunsT } from "../i18n/runs";

// TerminalTranscript renders the run's events as a chronological
// flat stream of "[hh:mm:ss.SSS] event_type | payload" lines,
// styled like a terminal log tail. Differentiator from the panels
// view: shows EVERY event (no visibility filter) and aligns the
// stream vertically so the operator can scan timing relations
// across tool calls.
//
// Coalescing: adjacent text + thinking events from the same turn
// merge into one wrapped block (user-confirmed). Without this the
// per-token deltas from streaming providers fill the screen with
// near-meaningless single-word lines.
//
// Auto-tail: scroll-to-bottom on new events ONLY when the operator
// is already near the bottom — don't yank them away from a line
// they're actively reading.

const TS_PAD = "             "; // 13 spaces; width of "[hh:mm:ss.SSS]"
const KIND_PAD_WIDTH = 11;       // longest kind label: "tool_result"

export interface TerminalTranscriptProps {
  events: TranscriptEvent[];
  // The page's translator for the meta lines; English when omitted.
  t?: RunsT;
}

export default function TerminalTranscript({ events, t = englishRunsT }: TerminalTranscriptProps) {
  const ref = useRef<HTMLDivElement | null>(null);
  // stickRef tracks whether the operator is pinned to the bottom (following
  // the tail). Starts true; the onScroll handler flips it when they scroll up
  // to read and back when they return to the bottom. So we follow live output
  // by default but never yank them off a line they're reading.
  const stickRef = useRef(true);
  const lines = useMemo(() => groupAppCalls(coalesceTextTerminal(withoutVoidedAttempts(events))).map((ev) => formatLine(ev, t)), [events, t]);

  // Depend on the events array (not lines.length): streaming text deltas
  // COALESCE into one line, so lines.length stays flat while the content
  // grows — keying on events.length would stall the tail mid-stream.
  useEffect(() => {
    const el = ref.current;
    if (el && stickRef.current) el.scrollTop = el.scrollHeight;
  }, [events]);

  const onScroll = () => {
    const el = ref.current;
    if (!el) return;
    stickRef.current = el.scrollHeight - el.scrollTop - el.clientHeight < 60;
  };

  return (
    <div ref={ref} className="terminal-transcript" onScroll={onScroll}>
      {lines.map((l, i) => (
        <TerminalRow key={l.key ?? i} line={l} />
      ))}
    </div>
  );
}

// TerminalRow renders one transcript line. Non-collapsible kinds (user
// messages, agent text, meta) render as a single static row. Collapsible
// kinds (tool results) scaffold to a one-line summary with a caret and
// expand to the full payload on click — so the scrollback stays scannable
// and only the operator's own messages + the agent's responses are open by
// default. Mirrors AgentDetailPane's EventCard collapse pattern.
function TerminalRow({ line }: { line: FormattedLine }) {
  const [open, setOpen] = useState<boolean>(line.defaultOpen ?? false);
  if (!line.collapsible) {
    return (
      <div className={`tl-row ${line.cls}`}>
        {/* Preserve newlines within a single coalesced text block;
            wrap long lines via CSS white-space: pre-wrap. */}
        <span className="tl-ts">{line.ts}</span>
        <span className="tl-kind">{line.kind}</span>
        <span className="tl-sep">|</span>
        <span className="tl-payload">{line.payload}</span>
      </div>
    );
  }
  // Collapsible row reuses the 4-column grid; the caret prefixes the payload
  // cell, and the expanded detail is a 5th grid child spanning all columns.
  const toggle = () => setOpen((v) => !v);
  return (
    <div
      className={`tl-row tl-collapsible ${line.cls} ${open ? "tl-open" : ""}`}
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
      <span className="tl-ts">{line.ts}</span>
      <span className="tl-kind">{line.kind}</span>
      <span className="tl-sep">|</span>
      <span className="tl-payload">
        <span className="tl-caret">{open ? "▼" : "▶"}</span>
        {open ? "" : line.payload}
      </span>
      {open && (
        // stopPropagation so selecting text in the expanded output doesn't
        // collapse the row.
        <div className="tl-detail" onClick={(e) => e.stopPropagation()}>
          {line.download && <InboxDownloadButton runId={line.download.runId} fileRef={line.download.ref} />}
          {line.volumeDownload && <VolumeDownloadButton downloadPath={line.volumeDownload} />}
          {line.full ?? line.payload}
        </div>
      )}
    </div>
  );
}

export interface FormattedLine {
  key: number | string;
  ts: string;     // "[hh:mm:ss.SSS]" or blank
  kind: string;   // padded to KIND_PAD_WIDTH
  cls: string;
  payload: string;     // collapsed/one-line view
  collapsible?: boolean; // tool results — scaffold + expand on click
  full?: string;         // full (multi-line) detail shown when expanded
  defaultOpen?: boolean; // start expanded (e.g. errors — actionable)
  download?: { runId: string; ref: string }; // a kept file the expanded row offers to save
  volumeDownload?: string; // a stored file's volume route the expanded row offers to save
}

// coalesceTextTerminal merges adjacent text + thinking events into
// one event whose `text` is the concatenated stream. Mirrors
// AgentDetailPane.tsx's coalesceText so the terminal view stays
// consistent with the panels view's text grouping. Other event
// types (tool_call, tool_result, usage, etc.) are NOT merged.
function coalesceTextTerminal(events: TranscriptEvent[]): TranscriptEvent[] {
  const out: TranscriptEvent[] = [];
  for (const ev of events) {
    const last = out[out.length - 1];
    const kind = ev.event?.type ?? ev.type;
    // Store-side records, not lines of the conversation: the prompt (read via
    // GET /v1/runs/{run_id}/prompt) and which model wrote a turn's reasoning.
    if (kind === "prompt_snapshot" || kind === "turn_reasoning") continue;
    const lastKind = last ? (last.event?.type ?? last.type) : "";
    if (last && (kind === "text" || kind === "thinking") && kind === lastKind) {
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

// Exported for tests: the pure event → row mapping behind the terminal view.
// The kind column and the key: value detail stay as the wire names them; the
// meta lines' words come from t (English by default).
export function formatLine(row: TranscriptEvent, t: RunsT = englishRunsT): FormattedLine {
  const fmt = formattersFor(t.locale);
  const secs = (ms: number) => fmt.number(ms / 1000, { minimumFractionDigits: 1, maximumFractionDigits: 1 });
  const ts = row.ts_ns > 0 ? `[${formatHMSms(row.ts_ns)}]` : TS_PAD;
  const ev = row.event ?? ({ type: row.type } as EventPayload);
  const kindRaw = ev.type ?? row.type ?? "?";
  const kind = kindRaw.padEnd(KIND_PAD_WIDTH).slice(0, KIND_PAD_WIDTH);
  const key = row.seq;
  switch (kindRaw) {
    case "text":
    case "thinking":
      return { key, ts, kind, cls: "tl-text", payload: ev.text ?? "" };
    case "tool_call": {
      const tu = ev.tool_use;
      const oneLineInput = tu?.input
        ? typeof tu.input === "string"
          ? oneLine(tu.input)
          : oneLine(JSON.stringify(tu.input))
        : "";
      // Expanded detail: the full input, pretty-printed when it's an object so
      // a Write's file content / a multi-field call is readable.
      const fullInput = tu?.input
        ? typeof tu.input === "string"
          ? tu.input
          : JSON.stringify(tu.input, null, 2)
        : "";
      const idTail = tu?.id ? ` ${tu.id.slice(0, 8)}` : "";
      // Collapsed by default: a tool call's input can be huge (a Write's whole
      // file body) and contaminates the scrollback — show name + id + a short
      // preview, expand on click.
      return {
        key, ts, kind, cls: "tl-tool",
        payload: `${tu?.name ?? "?"}${idTail} ${truncate(oneLineInput, 80)}`.trimEnd(),
        collapsible: true,
        full: `${tu?.name ?? "?"}${idTail}\n${fullInput}`.trimEnd(),
      };
    }
    case "tool_result": {
      const id = toolResultId(ev);
      const idTail = id ? `${id.slice(0, 8)} ` : "";
      const text = ev.text ?? "";
      return {
        key, ts, kind,
        cls: ev.is_error ? "tl-error" : "tl-result",
        // Collapsed by default: a TRUNCATED one-line summary the operator can
        // scan (oneLine alone only flattens whitespace — a big result would
        // still render in full and defeat the fold); click to expand the full
        // output. Errors start open (actionable).
        payload: `${idTail}${truncate(oneLine(text), 100)}`,
        collapsible: true,
        full: `${idTail}${text}`.trimEnd(),
        defaultOpen: !!ev.is_error,
      };
    }
    case "usage":
      return {
        key, ts, kind, cls: "tl-usage",
        payload: `in=${ev.usage?.input_tokens ?? 0} out=${ev.usage?.output_tokens ?? 0}${ev.usage?.model ? ` model=${ev.usage.model}` : ""}`,
      };
    case "done":
      return {
        key, ts, kind, cls: "tl-done",
        payload: `stop_reason=${ev.stop_reason ?? "?"}${ev.usage?.model ? ` model=${ev.usage.model}` : ""}`,
      };
    case "retry": {
      const r = ev.retry ?? {};
      return {
        key, ts, kind, cls: "tl-retry",
        payload: `${r.provider ?? "?"} #${r.attempt ?? "?"} wait=${r.wait_ms ?? 0}ms ${r.reason ?? ""}`.trimEnd(),
      };
    }
    case "error":
      return { key, ts, kind, cls: "tl-error", payload: oneLine(ev.error ?? "") };
    case "interruption_pending": {
      const i = ev.interruption;
      const opts = i?.options && i.options.length > 0 ? ` [${i.options.join(" | ")}]` : "";
      return {
        key, ts, kind, cls: "tl-interrupt",
        payload: `❓ ${oneLine(i?.question ?? "")}${opts}`.trimEnd(),
      };
    }
    case "steer":
      // operator-injected mid-run instruction; "»" marks it as operator input.
      return { key, ts, kind, cls: "tl-steer", payload: `» ${oneLine(ev.user_input?.text ?? "")}` };
    case "user_echo":
      // client-only echo of the operator's own message (initial prompt /
      // steer / continuation). "❯" marks it as the operator's input, distinct
      // from the agent's text and from a drained `steer` frame. Rendered in
      // full (pre-wrap) like agent text — the operator wants to re-read it.
      return { key, ts, kind, cls: "tl-user", payload: `❯ ${ev.text ?? ""}` };
    case "awaiting_input":
      return { key, ts, kind, cls: "tl-meta", payload: t("runs.terminal.awaiting") };
    case "queued": {
      // The run was accepted but waits for a run slot: its user's cap of runs
      // is in use, or its tenant's, or every slot of the runtime is taken. A team
      // walk waits for a place in its walk group.
      const a = ev.admission;
      const pos = a?.position ? t("runs.terminal.position", { n: a.position }) : "";
      const why =
        a?.reason === "user_cap"
          ? t("runs.terminal.queued.userCap")
          : a?.reason === "tenant_cap"
            ? t("runs.terminal.queued.tenantCap")
            : a?.reason === "sub_run_cap"
              ? t("runs.terminal.queued.subRunCap")
              : a?.reason === "walk_limit"
                ? t("runs.terminal.queued.walkLimit")
                : t("runs.terminal.queued.slot");
      return { key, ts, kind, cls: "tl-meta", payload: `${why}${pos}` };
    }
    case "admitted": {
      const ms = ev.admission?.wait_ms ?? 0;
      return { key, ts, kind, cls: "tl-meta", payload: t("runs.terminal.admitted", { seconds: secs(ms) }) };
    }
    case "call_queued": {
      // One of the run's model calls waits for its provider: every slot of
      // its call lane is taken, or the provider has its cap of models loaded.
      const a = ev.admission;
      const pos = a?.position ? t("runs.terminal.position", { n: a.position }) : "";
      const why =
        a?.reason === "models_in_flight" ? t("runs.terminal.callQueued.models") : t("runs.terminal.callQueued.slot");
      return {
        key, ts, kind, cls: "tl-meta",
        payload: t("runs.terminal.callQueued", { provider: a?.provider ?? t("runs.terminal.provider"), why, position: pos }),
      };
    }
    case "call_admitted": {
      const a = ev.admission;
      const ms = a?.wait_ms ?? 0;
      return {
        key, ts, kind, cls: "tl-meta",
        payload: t("runs.terminal.callAdmitted", { provider: a?.provider ?? t("runs.terminal.provider"), seconds: secs(ms) }),
      };
    }
    case "subagent_hold": {
      // A sub-agent this run started is held for a verdict: this run waits on
      // it, and the verdict goes to the child's run.
      const h = ev.subagent_hold;
      const who = `${h?.subagent ?? t("runs.terminal.subagent")} (${(h?.subagent_run_id ?? "").slice(0, 12)})`;
      if (h?.state === "released") {
        return {
          key, ts, kind, cls: "tl-meta",
          payload: t("runs.terminal.released", { who, status: h.status ?? t("runs.terminal.ended") }),
        };
      }
      const by = h?.held_by ? t("runs.terminal.heldBy", { who: h.held_by }) : "";
      const round = h?.round && h.round > 1 ? t("runs.terminal.round", { n: h.round }) : "";
      return { key, ts, kind, cls: "tl-interrupt", payload: t("runs.terminal.held", { who, by, round }) };
    }
    case "context_compaction": {
      // The conversation before this point was summarized to free context.
      const before = ev.context_compaction?.before_tokens ?? 0;
      const after = ev.context_compaction?.after_tokens ?? 0;
      const sizes = before > 0 && after > 0 ? ` (~${fmtTokens(before)} → ~${fmtTokens(after)})` : "";
      return { key, ts, kind, cls: "tl-meta", payload: t("runs.terminal.compacted", { sizes }) };
    }
    case "context_evict": {
      // Each phase gets its own line: a deferred eviction may be applied much
      // later, or not before the run ends, so the request is not hidden.
      const e = ev.context_evict;
      const count = e?.tool_use_ids?.length ?? 0;
      const reason = e?.reason ? `: ${oneLine(e.reason)}` : "";
      if (e?.phase !== "applied") {
        return { key, ts, kind, cls: "tl-meta", payload: t("runs.terminal.evictRequested", { count, reason }) };
      }
      const chars = e.freed_chars ?? 0;
      const freed = chars > 0 ? t("runs.terminal.evictFreed", { chars: fmt.number(chars) }) : "";
      return { key, ts, kind, cls: "tl-meta", payload: t("runs.terminal.evicted", { count, freed, reason }) };
    }
    case "limit": {
      // RFC AW per-scope token-budget crossing — a banner line, amber for a
      // soft warning, red for a hard cap (colored via .limit-banner in CSS).
      const li = ev.limit;
      const sev = li?.severity === "hard" ? "hard" : "soft";
      const icon = sev === "hard" ? "⛔" : "⚠";
      const who = limitWho(li, t);
      const when = limitWhen(li, t);
      const used = fmt.number(li?.used ?? 0);
      const limit = fmt.number(li?.limit ?? 0);
      return {
        key, ts, kind, cls: `limit-banner ${sev}`,
        payload: t("runs.terminal.limit", { icon, severity: sev, who, used, limit, when }).trimEnd(),
      };
    }
    case "app_call": {
      // A workspace program's call through its run (RFC IO), or a fold of
      // the adjacent calls of one binding (groupAppCalls). A call that was
      // refused or failed is red and starts open.
      const calls = appCallsOf(ev);
      if (calls.length === 0) return { key, ts, kind, cls: "tl-other", payload: oneLine(JSON.stringify(ev)) };
      const bad = calls.length === 1 && (calls[0].outcome === "refused" || calls[0].outcome === "error");
      return {
        key, ts, kind, cls: bad ? "tl-error" : "tl-tool",
        payload: appCallGroupLine(calls, t),
        collapsible: true,
        full: appCallDetail(calls, t),
        defaultOpen: bad,
      };
    }
    case "file_captured": {
      // A file a tool returned, kept in the run's inbox in place of its
      // bytes. One line; the full record (sha256, the run) when expanded.
      const f = ev.file;
      if (!f) return { key, ts, kind, cls: "tl-other", payload: oneLine(JSON.stringify(ev)) };
      const full = [`ref: ${f.ref}`, `media_type: ${f.media_type}`, `size: ${f.size}`, `sha256: ${f.sha256}`, `origin: ${f.origin}`];
      if (f.run_id) full.push(`run_id: ${f.run_id}`);
      const runId = f.run_id || row.run_id;
      return {
        key, ts, kind, cls: "tl-tool", collapsible: true, payload: fileCapturedLine(f, t), full: full.join("\n"),
        download: f.ref && runId ? { runId, ref: f.ref } : undefined,
      };
    }
    case "file_stored": {
      // A file the File tool wrote into a named volume (RFC HS): it outlives
      // the run. One line; the full record when expanded, with a download
      // only when the volume is open to downloads.
      const f = ev.file;
      if (!f) return { key, ts, kind, cls: "tl-other", payload: oneLine(JSON.stringify(ev)) };
      const full = Object.entries(f)
        .filter(([, v]) => v !== undefined && v !== "")
        .map(([k, v]) => `${k}: ${v}`);
      return {
        key, ts, kind, cls: "tl-tool", collapsible: true, payload: fileStoredLine(f, t), full: full.join("\n"),
        volumeDownload: volumeDownloadPath(f) || undefined,
      };
    }
    case "transcription": {
      // One OCR or speech-to-text pass a tool call made: what it read and
      // spent. A dry run is an estimate, a failure reads as one. The run, the
      // output and the tokens when expanded.
      const tr = ev.transcription;
      if (!tr) return { key, ts, kind, cls: "tl-other", payload: oneLine(JSON.stringify(ev)) };
      const cls = tr.dry_run ? "tl-meta" : tr.status === "failed" ? "tl-error" : "tl-tool";
      return { key, ts, kind, cls, collapsible: true, payload: transcriptionLine(tr, t), full: transcriptionDetail(tr, t) };
    }
    case "hook_decision": {
      // Collapsed to a one-line "who did what to which call" summary; the
      // expanded view carries the rewritten input / appended context, which
      // can be large.
      const hd = ev.hook_decision;
      if (!hd) return { key, ts, kind, cls: "tl-other", payload: oneLine(JSON.stringify(ev)) };
      return { key, ts, kind, ...hookDecisionLine(hd, t), collapsible: true };
    }
    case "team_decision": {
      // On a team walk's own run: which way a decision state sent the walk.
      // The model's whole answer (probabilities, the unrouted answers) is the
      // expanded view.
      const td = ev.team_decision;
      if (!td) return { key, ts, kind, cls: "tl-other", payload: oneLine(JSON.stringify(ev)) };
      return {
        key, ts, kind, cls: "tl-tool", collapsible: true,
        payload: t("runs.terminal.teamDecided", { state: td.state, edge: td.edge, next: td.next }),
        full: JSON.stringify(td.answer, null, 2),
      };
    }
    case "team_progress": {
      const p = ev.team_progress;
      if (!p) return { key, ts, kind, cls: "tl-other", payload: oneLine(JSON.stringify(ev)) };
      const where = p.iteration
        ? t("runs.terminal.teamRound", { state: p.state, n: p.iteration, max: p.iteration_limit ?? 0 })
        : t("runs.terminal.teamEnd", { state: p.state });
      const takes = (p.takes ?? []).map((x) => `${x.from} → ${x.to} (${x.on}) ${x.taken}/${x.max_takes}`);
      return {
        key, ts, kind, cls: "tl-meta",
        payload: [where, ...(p.limit ? [t("runs.terminal.teamLimited")] : []), ...takes].join(" · "),
      };
    }
    case "team_step": {
      const s = ev.team_step;
      if (!s) return { key, ts, kind, cls: "tl-other", payload: oneLine(JSON.stringify(ev)) };
      const went = `${s.edge ?? ""}${s.next ? ` → ${s.next}` : ""}`.trim();
      return {
        key, ts, kind, cls: s.outcome === "failed" ? "tl-error" : "tl-meta",
        payload: [
          `${s.state}: ${t(`runs.terminal.teamStep.${s.outcome}`)}`,
          ...(went ? [went] : []),
          ...(s.limit ? [t("runs.terminal.teamStepLimited")] : []),
          ...(s.error ? [oneLine(s.error)] : []),
        ].join(" · "),
      };
    }
    case "review_verdict": {
      const v = ev.review_verdict;
      if (!v) return { key, ts, kind, cls: "tl-other", payload: oneLine(JSON.stringify(ev)) };
      return { key, ts, kind, cls: "tl-meta", payload: t("runs.terminal.reviewVerdict", { verdict: t(`runs.terminal.reviewVerdict.${v.verdict}`), round: v.round }) };
    }
    case "started":
      return { key, ts, kind, cls: "tl-meta", payload: "" };
    case "session":
    case "agent":
      return { key, ts, kind, cls: "tl-meta", payload: oneLine(JSON.stringify(ev)) };
    case "user_input": {
      // v0.9.x: user_input's payload lives on the sidecar (the raw
      // segments JSON). Show the first user-role segment's text as a
      // one-liner; system-role segments are skipped because the
      // dedicated system_prompt event already surfaces them.
      const segs = promptSegments(row.payload);
      const userSeg = segs.find((s) => s.role === "user");
      const text = userSeg?.content?.[0]?.text ?? "";
      // Operator messages render in full (expanded), like agent text — only
      // tool results are scaffolded. Preserve newlines via CSS pre-wrap.
      return { key, ts, kind, cls: "tl-text", payload: text };
    }
    case "system_prompt": {
      // v0.9.x: same sidecar pattern as user_input. Surface the
      // first line of the resolved prompt + an agent_def_id chip
      // when present so operators eyeballing the terminal stream
      // can correlate two runs' prompt versions at a glance.
      const p = row.payload as SystemPromptPayload | undefined;
      const head = p?.system_prompt ?? "";
      const tail = p?.agent_def_id ? ` [${p.agent_def_id}]` : "";
      return { key, ts, kind, cls: "tl-text", payload: oneLine(head) + tail };
    }
    case "capability_inert": {
      // A tool the caller's access rules withheld: the pane's AclRemovedNotice
      // already says so, so the stream keeps a short marker, not the raw event.
      // Condensed rather than dropped: AgentDetailPane renders this transcript
      // without the notice. Other gates keep the raw line.
      const ci = ev.capability_inert;
      if (ci?.gate === "acl" && ci.tool) {
        return { key, ts, kind, cls: "tl-meta", payload: t("runs.terminal.aclWithheld", { tool: ci.tool }) };
      }
      // An MCP server whose tools could not be listed: the message says which,
      // why and what to do.
      if (ci?.gate === "mcp_discovery" && ci.message) {
        return { key, ts, kind, cls: "tl-meta", payload: oneLine(ci.message) };
      }
      return { key, ts, kind, cls: "tl-other", payload: oneLine(JSON.stringify(ev)) };
    }
    default:
      return { key, ts, kind, cls: "tl-other", payload: oneLine(JSON.stringify(ev)) };
  }
}

// Decisions that stopped something: the call never ran, the model was sent
// back, or the message was thrown away.
const HOOK_REFUSALS = new Set(["deny", "block", "drop"]);

// hookDecisionLine renders what a hook did as "⛨ <hook> <phase> <target> —
// <what happened>". The target is the tool for a tool phase and the channel
// for channel_publish; a run phase (agent_stop, ...) has none.
function hookDecisionLine(hd: HookDecisionEventInfo, t: RunsT): Pick<FormattedLine, "cls" | "payload" | "full"> {
  const target = hd.tool_name || hd.channel || "";
  const head = ["⛨", hd.hook || "?", hd.phase || "?", target].filter(Boolean).join(" ");
  const reason = hd.reason ? oneLine(hd.reason) : "";
  const withReason = (what: string) =>
    reason ? t("runs.terminal.hook.withReason", { what, reason: truncate(reason, 100) }) : what;
  let what: string;
  switch (hd.decision) {
    case "rewrite_input":
      what = t("runs.terminal.hook.rewroteInput");
      break;
    case "rewrite_output":
      what = t("runs.terminal.hook.rewroteOutput");
      break;
    case "rewrite_body":
      what = t("runs.terminal.hook.rewroteMessage");
      break;
    case "context":
      what = hd.additional_context
        ? t("runs.terminal.hook.addedContextWith", { context: truncate(oneLine(hd.additional_context), 100) })
        : t("runs.terminal.hook.addedContext");
      break;
    case "hold":
      what = withReason(t("runs.terminal.hook.held"));
      break;
    case "unavailable":
      what = withReason(
        hd.fail_mode
          ? t("runs.terminal.hook.unavailableFail", { mode: hd.fail_mode })
          : t("runs.terminal.hook.unavailable"),
      );
      break;
    default:
      what = withReason(hd.decision || "?");
  }
  const closed = hd.decision === "unavailable" && hd.fail_mode === "closed";
  const cls = HOOK_REFUSALS.has(hd.decision) || closed
    ? "tl-error"
    : hd.decision === "hold"
      ? "tl-interrupt"
      : "tl-tool";

  // Expanded view: every field the event carries, one per line, with the
  // rewritten input pretty-printed and the reason / context unflattened.
  const full: string[] = [`hook: ${hd.hook || "?"}`, `phase: ${hd.phase || "?"}`];
  if (hd.tool_name || hd.tool_use_id) {
    full.push(`tool: ${[hd.tool_name, hd.tool_use_id && `(${hd.tool_use_id})`].filter(Boolean).join(" ")}`);
  }
  if (hd.channel || hd.message_id) {
    full.push(`channel: ${[hd.channel, hd.message_id && `(message ${hd.message_id})`].filter(Boolean).join(" ")}`);
  }
  full.push(`decision: ${hd.decision || "?"}`);
  if (hd.fail_mode) full.push(`fail_mode: ${hd.fail_mode}`);
  if (hd.reason) full.push(`reason: ${hd.reason}`);
  if (hd.updated_input !== undefined) {
    const input = typeof hd.updated_input === "string"
      ? hd.updated_input
      : JSON.stringify(hd.updated_input, null, 2);
    full.push(`updated_input:\n${input}`);
  }
  if (hd.additional_context) full.push(`additional_context:\n${hd.additional_context}`);

  return { cls, payload: `${head} — ${what}`, full: full.join("\n") };
}

function oneLine(s: string): string {
  return s.replace(/\s+/g, " ").trim();
}

function truncate(s: string, n: number): string {
  return s.length > n ? s.slice(0, n) + "…" : s;
}

// fmtTokens renders a rough token count compactly (1234 → "1.2k").
function fmtTokens(n: number): string {
  return n >= 1000 ? `${(n / 1000).toFixed(1)}k` : String(n);
}

function formatHMSms(ns: number): string {
  const ms = Math.floor(ns / 1_000_000);
  const d = new Date(ms);
  return `${pad2(d.getHours())}:${pad2(d.getMinutes())}:${pad2(d.getSeconds())}.${pad3(d.getMilliseconds())}`;
}

function pad2(n: number): string {
  return n < 10 ? `0${n}` : String(n);
}

function pad3(n: number): string {
  return String(n).padStart(3, "0");
}
