import type { Catalog } from "@loomcycle/i18n/catalog";

// The package's own English (RFC HQ): the chrome around the fields, the hook
// events, and the problems the hooks editor reports. The fields' own labels and
// hints stay in the registries, whose English is the fallback for the derived
// keys `<kind>.<field path>.{label,hint,placeholder,unsetMeans}` and
// `<kind>.group.<id>.{name,hint}` (see registryMessages).
//
// Namespace: "def-fields", so a full key reads "def-fields.list.search".
export const NAMESPACE = "def-fields";

export const en = {
  // ---- the folded list ----
  "list.search": "Search parameters…",
  "list.modifiedOnly": "modified only",
  "list.noMatch": "No parameter matches that filter.",
  "list.setCount": "{count} set",
  "list.moreAdvanced": { one: "+ {count} more advanced", other: "+ {count} more advanced" },
  "list.hideAdvanced": "− hide advanced",

  // ---- one row ----
  "row.clear": "clear",
  "row.clearRestores": "Clear — {unsetMeans}",
  "row.clearInherit": "Clear (inherit)",
  "row.inherited": "inherited",
  "row.notSet": "Not set on this def",
  "row.codeReadOnly": "Read-only: you may not store new or changed code on this server. Ask its operator. You can remove the code.",

  // ---- controls ----
  "control.on": "on",
  "control.off": "off",
  "control.inherit": "(inherit)",
  "control.add": "add…",
  "control.remove": "Remove {item}",
  "control.key": "key",
  "control.value": "value",
  "control.addEntry": "+ add entry",
  "control.removeItem": "Remove item {index}",
  "control.addItem": "+ add",
  "control.invalidJson": "invalid JSON",

  // ---- the hooks editor ----
  "hooks.kind.webhook": "webhook",
  "hooks.kind.ref": "HookDef",
  "hooks.moveUp": "Move up",
  "hooks.moveDown": "Move down",
  "hooks.removeHook": "Remove hook",
  "hooks.refPlaceholder": "hook-name or hook-name@3",
  "hooks.refLabel": "HookDef name",
  "hooks.webhookNamePlaceholder": "name",
  "hooks.webhookName": "Webhook name",
  "hooks.webhookUrl": "Webhook URL",
  "hooks.failMode": "Fail mode",
  "hooks.failOpen": "fail open — a failed call lets the action through",
  "hooks.failClosed": "fail closed — a failed call blocks it",
  "hooks.timeoutPlaceholder": "timeout ms (default)",
  "hooks.timeout": "Timeout in milliseconds",
  "hooks.headerPlaceholder": "header",
  "hooks.headerName": "Header name",
  "hooks.headerValuePlaceholder": "value, or $cred:<name>",
  "hooks.headerValue": "Header value",
  "hooks.removeHeader": "Remove header {name}",
  "hooks.addHeader": "+ header",
  "hooks.removeToolHooks": "Remove {tool}'s hooks",
  "hooks.toolPlaceholder": "tool",
  "hooks.tool": "Tool",
  "hooks.event": "Event",
  "hooks.kind": "Hook kind",
  "hooks.addRef": "a HookDef",
  "hooks.addWebhook": "an inline webhook",
  "hooks.add": "+ add hook",
  "hooks.unnamed": "(unnamed webhook)",

  // What each event means (HOOK_EVENT_HINTS is built from these).
  "hooks.event.pre": "before a tool call — may deny it or rewrite its input",
  "hooks.event.post": "after a tool call — may rewrite its result or add context",
  "hooks.event.post_failure": "after a tool call that failed",
  "hooks.event.agent_start": "once, before the first model call — may deny the run or add context",
  "hooks.event.agent_stop": "each time the model finishes an answer — may send it back or hold it for review",
  "hooks.event.subagent_start": "before a sub-agent starts — may deny it",
  "hooks.event.subagent_stop": "after a sub-agent ends — may deny or annotate its result",
  "hooks.event.pre_compact": "before the context is compacted — may decline it",
  "hooks.event.post_compact": "after a compaction (observe only)",
  "hooks.event.run_end": "when the run ends, whatever its outcome (observe only)",
  "hooks.event.channel_publish":
    "each message published to the channel, before any reader sees it — may release it (rewritten or not), drop it or hold it",

  // What the runtime would refuse about a hook entry.
  "problem.nameRequired": "a name is required",
  "problem.nameTooLong": "a name is at most 128 characters",
  "problem.nameEmptySegment": "a name has no empty segment (no leading, trailing or double /)",
  "problem.nameChars": "a name is letters, digits, _ and -, with / between segments",
  "problem.headerNoName": "a header needs a name",
  "problem.headerChars": "header {name}: a name is letters, digits, - and _",
  "problem.headerReserved": "header {name} is set by the call itself",
  "problem.headerLineBreak": "header {name}: a value cannot contain a line break",
  "problem.version": "the version after @ must be a positive number",
  "problem.webhook": "webhook: {problem}",
  "problem.url": "the url must start with http:// or https://",
  "problem.timeout": "timeout_ms cannot be negative",
} as const satisfies Catalog;

export type EnKey = keyof typeof en;

/** Keys a translation may leave identical to the English: product names. */
export const SAME_AS_ENGLISH: readonly string[] = ["hooks.kind.ref"];
