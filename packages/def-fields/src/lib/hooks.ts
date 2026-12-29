// The hook-entry model the hooks editor reads and writes. It mirrors the shape
// the runtime stores (internal/hooks/entry.go): wherever a hook is attached —
// an agent's hooks, a tool's own hooks, a team state or the walk — the value is
// a map from event to an ordered list of entries, and an entry is either the
// NAME of a HookDef ("gate", or "gate@3" pinned) or an inline webhook object.

import { buildState, makeT } from "@loomcycle/i18n";
import { NAMESPACE, en, type EnKey } from "../i18n/en";

const EVENT_PREFIX = "hooks.event.";

/** An inline webhook: the compatible home for what used to be registered. */
export interface InlineWebhook {
  name: string;
  url: string;
  fail_mode?: "open" | "closed";
  timeout_ms?: number;
  /** Sent with each call; a value may name a credential as $cred:<name>. */
  headers?: Record<string, string>;
  /** Keys of the top run's metadata each call is sent. No control edits it;
   *  it is carried so that editing the hook does not delete it. */
  root_metadata_keys?: string[];
}

/** A HookDef name (optionally @version) or an inline webhook. */
export type HookEntry = string | InlineWebhook;

/** event -> the entries attached under it, in the order they run. */
export type EventHooks = Record<string, HookEntry[]>;

/** tool name -> that tool's own pre / post / post_failure hooks. */
export type ToolHooks = Record<string, EventHooks>;

/** The events a tool's own hooks answer. */
export const TOOL_HOOK_EVENTS = ["pre", "post", "post_failure"] as const;

/** Every event an agent-level hooks map may carry: the tool events (applied to
 *  every tool) and the run's lifecycle. */
export const AGENT_HOOK_EVENTS = [
  ...TOOL_HOOK_EVENTS,
  "agent_start",
  "agent_stop",
  "subagent_start",
  "subagent_stop",
  "pre_compact",
  "post_compact",
  "run_end",
] as const;

/** The event a channel's hooks answer: each message published to it, before
 *  any reader sees it. Only a channel attaches it. */
export const CHANNEL_HOOK_EVENTS = ["channel_publish"] as const;

/** Every event a HookDef may answer. */
export const HOOKDEF_EVENTS = [...AGENT_HOOK_EVENTS, ...CHANNEL_HOOK_EVENTS] as const;

/** What an event means, for the editor's labels, in English. The editor shows
 *  the translation of `hooks.event.<event>` where a catalog has it. */
export const HOOK_EVENT_HINTS: Record<string, string> = Object.fromEntries(
  Object.entries(en)
    .filter(([k]) => k.startsWith(EVENT_PREFIX))
    .map(([k, v]) => [k.slice(EVENT_PREFIX.length), v as string]),
);

export const isInline = (e: HookEntry): e is InlineWebhook => typeof e === "object" && e !== null;

/** entryLabel names an entry the way hook decisions do. */
export function entryLabel(e: HookEntry): string {
  return isInline(e) ? e.name || en["hooks.unnamed"] : e;
}

function asEntry(v: unknown): HookEntry | null {
  if (typeof v === "string") return v;
  if (v && typeof v === "object" && !Array.isArray(v)) {
    const o = v as Record<string, unknown>;
    const out: InlineWebhook = {
      name: typeof o.name === "string" ? o.name : "",
      url: typeof o.url === "string" ? o.url : "",
    };
    if (o.fail_mode === "open" || o.fail_mode === "closed") out.fail_mode = o.fail_mode;
    if (typeof o.timeout_ms === "number") out.timeout_ms = o.timeout_ms;
    if (o.headers && typeof o.headers === "object" && !Array.isArray(o.headers)) {
      const h: Record<string, string> = {};
      for (const [k, x] of Object.entries(o.headers as Record<string, unknown>)) {
        if (typeof x === "string") h[k] = x;
      }
      if (Object.keys(h).length > 0) out.headers = h;
    }
    if (Array.isArray(o.root_metadata_keys)) {
      const keys = o.root_metadata_keys.filter((k): k is string => typeof k === "string");
      if (keys.length > 0) out.root_metadata_keys = keys;
    }
    return out;
  }
  return null;
}

/** asEventHooks reads an overlay value as an event map, dropping anything the
 *  runtime could not have stored. */
export function asEventHooks(v: unknown): EventHooks {
  if (!v || typeof v !== "object" || Array.isArray(v)) return {};
  const out: EventHooks = {};
  for (const [event, list] of Object.entries(v as Record<string, unknown>)) {
    if (!Array.isArray(list)) continue;
    out[event] = list.map(asEntry).filter((e): e is HookEntry => e !== null);
  }
  return out;
}

/** asToolHooks reads an overlay value as a tool -> event map. */
export function asToolHooks(v: unknown): ToolHooks {
  if (!v || typeof v !== "object" || Array.isArray(v)) return {};
  const out: ToolHooks = {};
  for (const [tool, ev] of Object.entries(v as Record<string, unknown>)) {
    out[tool] = asEventHooks(ev);
  }
  return out;
}

/** pruneEventHooks drops events with no entries, and returns undefined for an
 *  empty map, so clearing the last hook leaves the key unset (inherit) rather
 *  than writing an empty object into the definition. */
export function pruneEventHooks(h: EventHooks): EventHooks | undefined {
  const out: EventHooks = {};
  for (const [event, list] of Object.entries(h)) {
    if (list.length > 0) out[event] = list;
  }
  return Object.keys(out).length > 0 ? out : undefined;
}

/** pruneToolHooks drops tools with no hooks left. Unlike events, a tool row
 *  the operator just added is kept while it is being filled in — the editor
 *  holds it in its own state — so this runs only on what is written out. */
export function pruneToolHooks(t: ToolHooks): ToolHooks | undefined {
  const out: ToolHooks = {};
  for (const [tool, ev] of Object.entries(t)) {
    const p = pruneEventHooks(ev);
    if (p && tool.trim() !== "") out[tool] = p;
  }
  return Object.keys(out).length > 0 ? out : undefined;
}

/** A problem the runtime would refuse, as a catalog key and its values, so the
 *  editor can show it in the page's language. `inner` is the problem a
 *  wrapping message ("webhook: …") reports. */
export interface HookProblem {
  key: EnKey;
  vars?: Readonly<Record<string, string | number>>;
  inner?: HookProblem;
}

/** The problem as text, through `t` (a translator, or English by default). */
export function problemText(
  p: HookProblem,
  t: (key: EnKey, vars?: Readonly<Record<string, string | number>>) => string = englishT,
): string {
  return t(p.key, p.inner ? { ...p.vars, problem: problemText(p.inner, t) } : p.vars);
}

const englishT = makeT(buildState({}), NAMESPACE, en);

const text = (p: HookProblem | null): string | null => (p ? problemText(p) : null);

/** The structured form of nameProblem. */
export function nameProblemOf(name: string): HookProblem | null {
  if (name === "") return { key: "problem.nameRequired" };
  if (name.length > 128) return { key: "problem.nameTooLong" };
  for (const seg of name.split("/")) {
    if (seg === "") return { key: "problem.nameEmptySegment" };
    if (!/^[A-Za-z0-9_-]+$/.test(seg)) return { key: "problem.nameChars" };
  }
  return null;
}

/** nameProblem mirrors the runtime's HookDef name rule: `/`-joined segments of
 *  letters, digits, _ and -. An inline webhook's name follows it too — it names
 *  the hook in decisions and in the host-widen permit. English. */
export function nameProblem(name: string): string | null {
  return text(nameProblemOf(name));
}

// The headers a webhook call sets itself; the runtime refuses them.
const RESERVED_HEADERS = new Set(["host", "content-type", "content-length", "accept", "transfer-encoding", "connection"]);

/** The structured form of headersProblem. */
export function headersProblemOf(h: Record<string, string> | undefined): HookProblem | null {
  for (const [k, v] of Object.entries(h ?? {})) {
    if (k === "") return { key: "problem.headerNoName" };
    if (!/^[A-Za-z0-9_-]+$/.test(k)) return { key: "problem.headerChars", vars: { name: k } };
    if (RESERVED_HEADERS.has(k.toLowerCase())) return { key: "problem.headerReserved", vars: { name: k } };
    if (/[\r\n]/.test(v)) return { key: "problem.headerLineBreak", vars: { name: k } };
  }
  return null;
}

/** headersProblem mirrors the runtime's header rule. English. */
export function headersProblem(h: Record<string, string> | undefined): string | null {
  return text(headersProblemOf(h));
}

/** The structured form of entryProblem. */
export function entryProblemOf(e: HookEntry): HookProblem | null {
  if (!isInline(e)) {
    let name = e;
    const at = e.lastIndexOf("@");
    if (at >= 0) {
      if (!/^[1-9][0-9]*$/.test(e.slice(at + 1))) return { key: "problem.version" };
      name = e.slice(0, at);
    }
    return nameProblemOf(name);
  }
  const n = nameProblemOf(e.name);
  if (n) return { key: "problem.webhook", inner: n };
  if (!e.url.startsWith("http://") && !e.url.startsWith("https://")) return { key: "problem.url" };
  if (e.timeout_ms !== undefined && e.timeout_ms < 0) return { key: "problem.timeout" };
  return headersProblemOf(e.headers);
}

/** entryProblem reports what the runtime would refuse about an entry, or null,
 *  in English. Checked here so an operator sees it beside the entry, not as a
 *  save error; the editor shows entryProblemOf translated. */
export function entryProblem(e: HookEntry): string | null {
  return text(entryProblemOf(e));
}
