import type { AppCallEventInfo, LimitEventInfo, TranscriptEvent } from "../api";
import { englishRunsT, type RunsT } from "../i18n/runs";
import { humanBytes } from "./fileCaptured";

// An app_call event is one call a workspace program made through its run (RFC
// IO). A program can make many calls a second, so the run page folds the
// adjacent calls of one workspace binding into one row under that workspace,
// the calls listed when the row is opened. Only ADJACENT calls fold: a model
// turn or a tool call between two of them ends the group, so the transcript
// stays in the order things happened.

function eventKind(ev: TranscriptEvent): string {
  return ev.event?.type ?? ev.type;
}

// groupAppCalls returns the events with each run of two or more adjacent
// app_call events of the same workspace and binding replaced by one event: the
// first's, with app_calls holding every call of the run in order. A lone call
// is left as it is.
export function groupAppCalls(events: TranscriptEvent[]): TranscriptEvent[] {
  const out: TranscriptEvent[] = [];
  for (const ev of events) {
    const a = eventKind(ev) === "app_call" ? ev.event?.app_call : undefined;
    const last = out[out.length - 1];
    const lastCalls = last && eventKind(last) === "app_call" ? (last.event?.app_calls ?? (last.event?.app_call ? [last.event.app_call] : [])) : [];
    const head = lastCalls[0];
    if (a && head && head.workspace_id === a.workspace_id && head.binding === a.binding) {
      out[out.length - 1] = { ...last, event: { ...last.event, app_calls: [...lastCalls, a] } };
      continue;
    }
    out.push(ev);
  }
  return out;
}

// appCallsOf is every call one (possibly grouped) app_call event stands for.
export function appCallsOf(ev: { app_call?: AppCallEventInfo; app_calls?: AppCallEventInfo[] }): AppCallEventInfo[] {
  if (ev.app_calls && ev.app_calls.length > 0) return ev.app_calls;
  return ev.app_call ? [ev.app_call] : [];
}

function workspaceName(a: AppCallEventInfo): string {
  return a.workspace || a.workspace_id || "?";
}

// appCallLine is one call as a line: the tool and the grant name it needed,
// how it ended (with the refusal's name), and how long it took. Tool, op and
// code stay as the wire names them. A summary record says how many calls went
// unrecorded one by one.
export function appCallLine(a: AppCallEventInfo, t: RunsT = englishRunsT): string {
  if (a.outcome === "unrecorded") {
    const count = (a.unrecorded ?? []).reduce((n, c) => n + (c.count ?? 0), 0);
    return `⇄ ${t("runs.terminal.appCall.unrecorded", { count })}`;
  }
  const what = [a.tool || "?", a.op].filter(Boolean).join(" ");
  let outcome: string;
  switch (a.outcome) {
    case "ok":
      outcome = t("runs.terminal.appCall.ok");
      break;
    case "refused":
      outcome = t("runs.terminal.appCall.refused", { code: a.code || "?" });
      break;
    case "error":
      outcome = t("runs.terminal.appCall.failed", { code: a.code || "?" });
      break;
    default:
      outcome = a.outcome || "?";
  }
  const seq = a.seq ? `#${a.seq} ` : "";
  return `⇄ ${seq}${what} · ${outcome} · ${t("runs.terminal.appCall.duration", { ms: String(a.duration_ms ?? 0) })}`;
}

// appCallCounts is how many calls the records stand for, and how many of
// them were refused or failed. A summary record (outcome "unrecorded")
// stands for the calls it counts, by their own outcomes, not for one call.
export function appCallCounts(calls: AppCallEventInfo[]): { total: number; refused: number; failed: number } {
  const n = { total: 0, refused: 0, failed: 0 };
  const add = (outcome: string, count: number) => {
    n.total += count;
    if (outcome === "refused") n.refused += count;
    if (outcome === "error") n.failed += count;
  };
  for (const c of calls) {
    if (c.outcome === "unrecorded") {
      for (const u of c.unrecorded ?? []) add(u.outcome, u.count ?? 0);
    } else {
      add(c.outcome, 1);
    }
  }
  return n;
}

// appCallGroupLine is the row a group (or a lone call) shows folded: the
// workspace, how many calls, and how many of them were refused or failed.
export function appCallGroupLine(calls: AppCallEventInfo[], t: RunsT = englishRunsT): string {
  if (calls.length === 1) return appCallLine(calls[0], t);
  const { total, refused, failed } = appCallCounts(calls);
  const head = t("runs.terminal.appCall.group", { workspace: workspaceName(calls[0]), count: total });
  if (refused === 0 && failed === 0) return `⇄ ${head}`;
  return `⇄ ${head} (${t("runs.terminal.appCall.problems", { refused, failed })})`;
}

// appCallDetail is what the row shows opened: every call's line with its
// sizes, and for a lone call its input and result as recorded.
export function appCallDetail(calls: AppCallEventInfo[], t: RunsT = englishRunsT): string {
  if (calls.length === 0) return "";
  const lines = [
    t("runs.terminal.appCall.workspace", { name: workspaceName(calls[0]), id: calls[0].workspace_id, binding: String(calls[0].binding) }),
  ];
  for (const c of calls) {
    if (c.outcome === "unrecorded") {
      lines.push(appCallLine(c, t));
      for (const u of c.unrecorded ?? []) {
        lines.push(`  ${[u.tool || "?", u.op].filter(Boolean).join(" ")} · ${u.outcome}${u.code ? ` ${u.code}` : ""} × ${u.count}`);
      }
      continue;
    }
    lines.push(`${appCallLine(c, t)} · ${humanBytes(c.request_bytes ?? 0)} → ${humanBytes(c.result_bytes ?? 0)}`);
  }
  if (calls.length === 1) {
    const c = calls[0];
    if (c.input) lines.push(t("runs.terminal.appCall.input", { text: c.input }));
    if (c.result) lines.push(t("runs.terminal.appCall.result", { text: c.result }));
  }
  return lines.join("\n");
}

// limitWho and limitWhen name a limit event's scope and window. A workspace
// program's model budget (scope app_binding, window binding) is named for
// what it is rather than by its raw scope.
export function limitWho(li: LimitEventInfo | undefined, t: RunsT = englishRunsT): string {
  if (!li) return "";
  if (li.scope === "app_binding") return t("runs.terminal.limit.appBinding", { id: li.scope_id || "?" });
  return li.scope_id ? `${li.scope} ${li.scope_id}` : li.scope;
}

export function limitWhen(li: LimitEventInfo | undefined, t: RunsT = englishRunsT): string {
  if (li?.window === "month") return t("runs.terminal.limit.month");
  if (li?.window === "binding") return t("runs.terminal.limit.binding");
  return li?.window ? t("runs.terminal.limit.window", { window: li.window }) : "";
}
