// @loomcycle/def-fields — the shareable editor surface for loomcycle substrate
// primitives.
//
// The package is deliberately PRESENTATIONAL: it has no client, no fetch, no
// knowledge of how a def is persisted. It takes a registry (what the parameters
// are), a sparse overlay value, and an onChange — so the loomcycle Web UI can
// wire it to `AgentDef create/fork` while loomboard wires the same components to
// a canvas node's own store, and neither inherits the other's data layer.
//
// Styles are NOT imported here: a consumer opts in with
// `import "@loomcycle/def-fields/styles.css"`, which keeps a host that supplies
// its own palette from having to fight ours.

export { FoldedFieldList } from "./FoldedFieldList";
export type { FoldedFieldListProps } from "./FoldedFieldList";

export { FieldRow } from "./components/FieldRow";
export type { FieldRowProps } from "./components/FieldRow";

export { FieldControl } from "./components/FieldControl";
export type { FieldControlProps } from "./components/FieldControl";

export type {
  DefRegistry,
  DefValue,
  FieldGroupSpec,
  FieldSpec,
  FieldType,
} from "./types";

// Overlay helpers. A host that builds its own arrangement of FieldRows still
// needs the sparse-overlay semantics (absent = inherit, present-zero = a real
// setting), and re-deriving them per host is exactly how that distinction gets
// lost.
export {
  clearField,
  countSet,
  fieldsInGroup,
  groupId,
  isSet,
  matchesQuery,
  setField,
  visibleFields,
} from "./lib/value";

// Registries, one per substrate kind.
export { agentDefRegistry, AGENTDEF_EXCLUDED } from "./registries/agentdef";
export { hookDefRegistry } from "./registries/hookdef";

// The hooks editor, for a host that places it outside a registry (a team
// state, a walk) — the same controls the agent registry renders.
export { HookEntryList, HookEventsControl, ToolHooksControl } from "./components/HookControls";
export {
  AGENT_HOOK_EVENTS,
  CHANNEL_HOOK_EVENTS,
  HOOKDEF_EVENTS,
  HOOK_EVENT_HINTS,
  TOOL_HOOK_EVENTS,
  asEventHooks,
  asToolHooks,
  entryProblem,
  entryProblemOf,
  headersProblem,
  headersProblemOf,
  nameProblem,
  nameProblemOf,
  problemText,
  pruneEventHooks,
  pruneToolHooks,
} from "./lib/hooks";
export type { EventHooks, HookEntry, HookProblem, InlineWebhook, ToolHooks } from "./lib/hooks";

// Localization (RFC HQ). The package's strings live in the "def-fields"
// namespace; `en` is the built-in English of its chrome, and registryMessages
// lists the texts of a registry under the keys the components look up, so a
// host that brings its own registry can ship a translation of it too. The
// Ukrainian and Russian bundles are the `locales/uk` and `locales/ru` entries.
export { en as defFieldsEnglish, NAMESPACE as DEF_FIELDS_NAMESPACE } from "./i18n/en";
export { registryMessages } from "./i18n/registry";
