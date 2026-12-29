import { useEffect, useMemo, useRef, useState } from "react";
import {
  AGENT_HOOK_EVENTS,
  FoldedFieldList,
  HookEventsControl,
  ToolHooksControl,
  agentDefRegistry,
  asEventHooks,
  asToolHooks,
  entryProblem,
  type DefRegistry,
  type DefValue,
} from "@loomcycle/def-fields";
import type { DefRow, LibraryEntry, SubstrateKind } from "../types";
import { codeLock } from "../lib/codeLock";
import { useLibraryData } from "../lib/dataLayer";
import { useErrorText } from "../lib/errorText";
import { editText, type EditMessage } from "../lib/editText";
import { keepHookRemovals } from "../lib/hookDefOverlay";
import { maskedSecretProblemOf } from "../lib/maskedSecrets";
import { useLibT } from "../i18n/text";

// LibraryEditModal — Library admin UI.
//
// Hybrid form for create / fork on the three substrate flavors. The
// common, high-value overlay fields render as structured inputs.
//
// An agent has TWO switchable edit surfaces over the same overlay:
//
//   Form — the curated layout below. Unchanged; still the default, and
//          still where most operators do most of their editing.
//   List — every AgentDef parameter, one row each, under collapsible
//          groups (@loomcycle/def-fields). Driven by a declarative
//          registry, so each parameter carries a typed control, its
//          bounds and an always-visible hint.
//
// The List replaced the raw JSON/YAML overlay box that used to be the
// only way to reach the ~27 parameters with no dedicated control. That
// box was unusable in practice: no validation until submit, no bounds,
// no explanation of what any key meant, and one missing comma sank the
// whole save. Its two predecessors failed the same way. The registry is
// the structural fix — a parameter is one entry, not a textarea.
//
// The ACTIVE surface is authoritative and switching pushes state into
// the other one first (see showList / showForm), so an edit made in one
// is never silently dropped by the other. allowed_hosts remains absent
// from both — it is a caller-authoritative trust boundary, set per-run.
//
// On submit, calls createDef() or forkDef() depending on `mode`. On
// refusal (substrate returns 422), the thrown jsonFetch error contains
// the `{code:"tool_refused", error:"<human text>", tool:"..."}` envelope
// — explainServerErrorOf() pattern-matches the text and renders a friendlier
// message above the action buttons.
//
// Visual structure mirrors AnswerModal in InterruptInbox.tsx — same
// .modal-overlay + .modal + .modal-buttons class anchors, plus
// .library-modal-* extensions for the wider layout.

export type ModalKind = "agent" | "skill" | "mcp-server";
// "clone" seeds a CREATE from an existing def (all fields pre-filled, name
// suggested + editable). Unlike "fork" it may WIDEN tools — it's a brand-new
// agent over the operator bearer, not a lineage version. Submit path = create.
export type ModalMode = "create" | "fork" | "clone";

export interface LibraryEditModalProps {
  kind: ModalKind;
  mode: ModalMode;
  // For mode="fork": the active row whose definition we pre-fill the
  // form with. The fork goes to the substrate; if `forkSource` is a
  // static-yaml synthetic row (def_id starts with "static:"), the
  // substrate auto-bootstraps a v1 lineage root from cfg before
  // attaching this fork as v2.
  forkSource?: DefRow;
  // For mode="create": the existing entry list so we can fail-fast on
  // name collisions before round-tripping the server. Optional —
  // server-side check is authoritative.
  existingNames?: LibraryEntry[];
  // RFC AU: whether the runtime permits dynamic stdio MCP servers
  // (LOOMCYCLE_MCP_ALLOW_DYNAMIC_STDIO). When false, the stdio transport
  // option is hidden — a stdio server would 422 anyway. From
  // principal.capabilities.mcp_allow_dynamic_stdio.
  stdioAllowed?: boolean;
  // The caller may not store new or changed code (code_authoring is false):
  // the code is shown, not edited.
  codeReadOnly?: boolean;
  onClose: () => void;
  onSaved: (row: DefRow) => void;
}

// Per-tier candidate row inside the agent's `models` override map.
// `models` is `Record<TierName, ModelCandidate[]>`. Operators rarely
// touch this — the empty per-tier list is the default and means "use
// the library Tiers map".
interface ModelCandidate {
  provider: string;
  model: string;
}

// Three fixed tier slots in the modal. The substrate doesn't enforce
// these specific names but they match the bundled examples + every
// existing operator yaml; rendering exactly three keeps the form
// scannable. Operators with custom tier names can still edit them via
// yaml (the substrate's overlay merge accepts any tier-name keys).
const AGENT_TIER_SLOTS = ["low", "middle", "high"] as const;
type TierSlot = (typeof AGENT_TIER_SLOTS)[number];

// The runtime's own numbers the form quotes: config.Sampling.Validate()'s cap
// on stop sequences, and the fan-out default when max_concurrent_children is 0.
const MAX_STOP_SEQUENCES = 8;
const RUNTIME_MAX_CONCURRENT_CHILDREN = 4;

export default function LibraryEditModal({
  kind,
  mode,
  forkSource,
  existingNames,
  stdioAllowed,
  codeReadOnly,
  onClose,
  onSaved,
}: LibraryEditModalProps) {
  const data = useLibraryData();
  const errorText = useErrorText();
  const t = useLibT();
  const [submitting, setSubmitting] = useState(false);
  const [submitErr, setSubmitErr] = useState<string | null>(null);

  // --- Common fields across all flavors
  // Clone suggests a distinct new name (the source can't be recreated under its
  // own name — a static name is refused and a dynamic one would re-version in
  // place) but leaves it editable; create/fork keep the source name as-is.
  const [name, setName] = useState(
    mode === "clone" ? suggestCloneName(forkSource?.name) : (forkSource?.name ?? ""),
  );
  const [description, setDescription] = useState<string>(
    pickString(forkSource?.definition, "description"),
  );
  // Promote default: ON for create (operator created it, they want it
  // active), OFF for fork (review the new version before activating).
  // Matches substrate tool defaults.
  const [promote, setPromote] = useState(mode === "create" || mode === "clone");

  // --- Agent-flavor structured fields (v0.11.6 — every editable
  // overlay field has its own input; no JSON catch-all).
  const [provider, setProvider] = useState(
    pickString(forkSource?.definition, "provider"),
  );
  const [model, setModel] = useState(
    pickString(forkSource?.definition, "model"),
  );
  const [tier, setTier] = useState(
    pickString(forkSource?.definition, "tier"),
  );
  const [effort, setEffort] = useState(
    pickString(forkSource?.definition, "effort"),
  );
  const [systemPrompt, setSystemPrompt] = useState(
    pickString(forkSource?.definition, "system_prompt"),
  );
  // RFC J inline code-js body. Shown only when provider is "code-js".
  const [codeBody, setCodeBody] = useState(
    pickString(forkSource?.definition, "code_body"),
  );
  const [tools, setTools] = useState(
    pickStringArray(forkSource?.definition, "tools").join(", "),
  );
  const [agentSkills, setAgentSkills] = useState(
    pickStringArray(forkSource?.definition, "skills").join(", "),
  );
  const [maxTokens, setMaxTokens] = useState(
    pickNumberAsString(forkSource?.definition, "max_tokens"),
  );
  const [maxIterations, setMaxIterations] = useState(
    pickNumberAsString(forkSource?.definition, "max_iterations"),
  );
  // max_context_tokens is the INPUT window, not the output cap — the two are a
  // step apart in the form and easy to confuse, which is why both inputs carry a
  // hint. On a local (Ollama) agent this becomes that agent's options.num_ctx, so
  // it is a real per-agent knob rather than only a budget; on a cloud model it can
  // lower the effective window but never raise it past the model's own.
  const [maxContextTokens, setMaxContextTokens] = useState(
    pickNumberAsString(forkSource?.definition, "max_context_tokens"),
  );
  // internal marks an agent as maintenance plumbing: its sessions are kept out of
  // the chat surfaces, which is also what keeps a consolidation pass from reading
  // them back as material. ONE-WAY on the substrate — applyOverlay does
  // `if ov.Internal { d.Internal = true }`, so a fork can set it and cannot clear
  // it. The checkbox says so rather than pretending unticking works.
  const [internal, setInternal] = useState(
    pickBool(forkSource?.definition, "internal"),
  );
  const [memoryQuotaBytes, setMemoryQuotaBytes] = useState(
    pickNumberAsString(forkSource?.definition, "memory_quota_bytes"),
  );
  const [maxConcurrentChildren, setMaxConcurrentChildren] = useState(
    pickNumberAsString(forkSource?.definition, "max_concurrent_children"),
  );
  const [memoryScopes, setMemoryScopes] = useState(() => {
    const arr = pickStringArray(forkSource?.definition, "memory_scopes");
    return { agent: arr.includes("agent"), user: arr.includes("user") };
  });
  const [agentProviders, setAgentProviders] = useState(
    pickStringArray(forkSource?.definition, "providers").join(", "),
  );
  const [modelsByTier, setModelsByTier] = useState<Record<TierSlot, ModelCandidate[]>>(
    () => pickModelsByTier(forkSource?.definition),
  );
  // Custom tier names in the source's `models` map that aren't in the
  // three fixed slots the modal renders. Surfaced as a warning so
  // operators don't silently lose them on fork (the substrate's
  // overlay merge does a FULL replacement of `models`, so emitting
  // any tier from this modal would otherwise drop the custom tiers
  // from the forked def).
  const droppedCustomTiers = useMemo(
    () => pickCustomTierNames(forkSource?.definition),
    [forkSource],
  );

  // --- Sampling (v0.28.0 per-agent LLM sampling block). String-typed
  // state, mirroring the number-as-string pattern above: blank = unset
  // (inherit provider/agent default), "0" = an EXPLICIT value. This is
  // load-bearing for `temperature` — 0.0 is deterministic, distinct from
  // "use the default" (the substrate's Sampling uses pointer fields for
  // exactly this reason), so the sampling parser must NOT drop "0".
  const [sampTemperature, setSampTemperature] = useState(
    pickNestedNumberAsString(forkSource?.definition, "sampling", "temperature"),
  );
  const [sampTopP, setSampTopP] = useState(
    pickNestedNumberAsString(forkSource?.definition, "sampling", "top_p"),
  );
  const [sampTopK, setSampTopK] = useState(
    pickNestedNumberAsString(forkSource?.definition, "sampling", "top_k"),
  );
  const [sampFrequencyPenalty, setSampFrequencyPenalty] = useState(
    pickNestedNumberAsString(forkSource?.definition, "sampling", "frequency_penalty"),
  );
  const [sampPresencePenalty, setSampPresencePenalty] = useState(
    pickNestedNumberAsString(forkSource?.definition, "sampling", "presence_penalty"),
  );
  const [sampSeed, setSampSeed] = useState(
    pickNestedNumberAsString(forkSource?.definition, "sampling", "seed"),
  );
  const [sampStop, setSampStop] = useState(
    pickSamplingStop(forkSource?.definition).join(", "),
  );

  // --- The List surface (agents only): the whole overlay, one row per
  // parameter. Seeded from the source def so a fork opens showing what it
  // actually inherits, and so a saved overlay round-trips visibly.
  //
  // Unlike the raw box this replaced, the List is not a place for "the keys
  // the form missed" — it covers EVERY parameter, the form's included. The
  // two surfaces edit one overlay; which one is authoritative is whichever is
  // on screen.
  const [surface, setSurface] = useState<"form" | "list">("form");
  // HookDef names, offered where a hook is named. Best effort: without them the
  // name is typed, and the save still checks it exists.
  const [hookNames, setHookNames] = useState<string[]>([]);
  useEffect(() => {
    if (kind !== "agent" || !data.listHooks) return;
    let cancelled = false;
    data.listHooks().then(
      (r) => { if (!cancelled) setHookNames((r.entries ?? []).map((e) => e.name)); },
      () => {},
    );
    return () => { cancelled = true; };
  }, [kind, data]);
  // Outbound webhook names, offered in the List surface's `webhooks` grant.
  // Best effort, like the hook names: a name may still be typed.
  const [webhookNames, setWebhookNames] = useState<string[]>([]);
  useEffect(() => {
    if (kind !== "agent" || !data.listOutboundWebhookNames) return;
    let cancelled = false;
    data.listOutboundWebhookNames().then(
      (names) => { if (!cancelled) setWebhookNames(names); },
      () => {},
    );
    return () => { cancelled = true; };
  }, [kind, data]);
  const agentRegistry = useMemo(() => withOptions(agentDefRegistry, "webhooks", webhookNames), [webhookNames]);
  const [listOverlay, setListOverlay] = useState<DefValue>(() =>
    sourceOverlay(forkSource?.definition),
  );

  // --- Skill-flavor specific
  const [skillBody, setSkillBody] = useState<string>(
    pickString(forkSource?.definition, "body"),
  );
  const [skillTools, setSkillTools] = useState<string>(
    pickStringArray(forkSource?.definition, "tools").join(", "),
  );

  // --- MCP-flavor specific
  type Transport = "http" | "streamable-http" | "stdio";
  const [mcpTransport, setMcpTransport] = useState<Transport>(
    (pickString(forkSource?.definition, "transport") as Transport) ||
      "streamable-http",
  );
  const [mcpUrl, setMcpUrl] = useState<string>(
    pickString(forkSource?.definition, "url"),
  );
  const [mcpHeaders, setMcpHeaders] = useState<{ key: string; value: string }[]>(
    () => {
      const h = pickStringMap(forkSource?.definition, "headers");
      const entries = Object.entries(h);
      return entries.length === 0
        ? [{ key: "", value: "" }]
        : entries.map(([key, value]) => ({ key, value }));
    },
  );
  // stdio transport (RFC AU / F31). Command runs on the loomcycle host — the
  // transport option is only shown when stdioAllowed.
  const [mcpCommand, setMcpCommand] = useState<string>(
    pickString(forkSource?.definition, "command"),
  );
  const [mcpArgs, setMcpArgs] = useState<string>(
    pickStringArray(forkSource?.definition, "args").join(", "),
  );
  const [mcpEnv, setMcpEnv] = useState<{ key: string; value: string }[]>(() => {
    const e = pickStringMap(forkSource?.definition, "env");
    const entries = Object.entries(e);
    return entries.length === 0
      ? [{ key: "", value: "" }]
      : entries.map(([key, value]) => ({ key, value }));
  });

  // One key per (mode, kind): the verb governs the noun's case in uk/ru, so
  // the two halves cannot be translated apart.
  const title = t(`edit.title.${mode}.${kind === "mcp-server" ? "mcp" : kind}`);

  // ESC closes the modal — small UX nicety matching standard dialog
  // behaviour. Submitting blocks the close path so a mid-flight save
  // doesn't get cancelled mid-request. Holding onClose in a ref keeps
  // the keydown listener registered exactly once instead of churning
  // on every parent re-render that recreates the inline onClose arrow
  // (LibraryView re-renders on every poll + every refreshKey bump).
  const onCloseRef = useRef(onClose);
  useEffect(() => {
    onCloseRef.current = onClose;
  });
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape" && !submitting) onCloseRef.current();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [submitting]);

  const validateLocal = (): EditMessage | null => {
    if (!name.trim()) return { key: "edit.problem.nameRequired" };
    if ((mode === "create" || mode === "clone") && existingNames) {
      const hit = existingNames.find((e) => e.name === name.trim());
      // A name is reclaimable when it has NO live active version and isn't
      // static — every version retired (the active pointer was cleared on
      // retire), so a fresh create just allocates the next version. Block
      // only a name that's static or has a live, non-retired active def
      // (mirrors the backend: AgentDefCreate refuses static names, but
      // versions onward otherwise). This is the soft-reclaim fix: a retired
      // agent no longer blocks recreating its name (e.g. to grant more tools).
      const reclaimable =
        hit &&
        !hit.in_static &&
        (!hit.active_def_id || hit.active_retired === true);
      if (hit && !reclaimable) {
        return { key: "edit.problem.nameTaken", vars: { name: name.trim() } };
      }
    }
    // The list surface edits the overlay directly, so its values are checked
    // against the overlay rather than the form's hooks — which are stale while
    // the list is up. The form branch below is unchanged: it validates the raw
    // INPUT text, which catches things the overlay cannot represent (a typed
    // negative that buildOverlay would silently drop).
    // Hooks live in the overlay on both surfaces (the form edits them there too).
    if (kind === "agent") {
      const hookErr = hooksProblemOf(listOverlay);
      if (hookErr) return hookErr;
    }
    if (kind === "agent" && surface === "list") {
      return validateAgentOverlay(listOverlay);
    }
    if (kind === "agent") {
      // Number inputs already refuse non-numeric via type="number";
      // explicit re-check here catches the "Number(undefined) is NaN"
      // edge + the operator who manually typed a negative.
      const numChecks: Array<[string, string]> = [
        ["max_tokens", maxTokens],
        ["max_context_tokens", maxContextTokens],
        ["max_iterations", maxIterations],
        ["memory_quota_bytes", memoryQuotaBytes],
        ["max_concurrent_children", maxConcurrentChildren],
      ];
      for (const [label, raw] of numChecks) {
        if (raw.trim() === "") continue; // empty = unset = OK
        const n = Number(raw);
        if (!Number.isFinite(n) || n < 0 || !Number.isInteger(n)) {
          return { key: "edit.problem.nonNegativeInteger", vars: { field: label, value: raw } };
        }
      }
      // A code-js agent's behaviour IS its inline body — refuse an empty
      // one locally (the substrate would reject it at create too, but a
      // local check is a clearer message). Only enforced for code-js so
      // LLM agents are unaffected.
      if (provider.trim() === "code-js" && !codeBody.trim()) {
        return { key: "edit.problem.codeBodyRequired" };
      }
      // Per-tier model rows: trim + drop empty pairs at submit time;
      // here just refuse partial rows (provider without model or
      // vice versa) so the operator sees the issue locally.
      for (const slot of AGENT_TIER_SLOTS) {
        for (const cand of modelsByTier[slot]) {
          const p = cand.provider.trim();
          const m = cand.model.trim();
          if ((p && !m) || (!p && m)) {
            return { key: "edit.problem.tierPartialRow", vars: { tier: slot } };
          }
        }
      }
      // Sampling range checks — mirror config.Sampling.Validate() so the
      // operator gets a per-field message instead of a 422 from the
      // substrate. These are guards, not authority: the provider API is
      // the final arbiter of per-model ranges. A blank field is unset
      // (skipped); "0" is a real value and IS range-checked.
      const sampErr = validateSampling({
        temperature: sampTemperature,
        top_p: sampTopP,
        top_k: sampTopK,
        frequency_penalty: sampFrequencyPenalty,
        presence_penalty: sampPresencePenalty,
        seed: sampSeed,
        stop: sampStop,
      });
      if (sampErr) return sampErr;
    }
    if (kind === "skill") {
      if (!skillBody.trim()) return { key: "edit.problem.skillBodyRequired" };
    }
    if (kind === "mcp-server") {
      const masked =
        mcpTransport === "stdio"
          ? maskedSecretProblemOf({ env: mcpEnv })
          : maskedSecretProblemOf({ url: mcpUrl, headers: mcpHeaders });
      if (masked) return masked;
      if (mcpTransport === "stdio") {
        if (!mcpCommand.trim()) return { key: "edit.problem.commandRequired" };
      } else {
        if (!mcpUrl.trim()) return { key: "edit.problem.urlRequired" };
        try {
          const u = new URL(mcpUrl.trim());
          if (u.protocol !== "http:" && u.protocol !== "https:") {
            return { key: "edit.problem.urlProtocol" };
          }
        } catch {
          return { key: "edit.problem.urlInvalid" };
        }
      }
    }
    return null;
  };

  // formOverlay is the overlay the FORM currently describes: the list's value
  // with every form-owned key REPLACED by what the form holds.
  //
  // Replacing rather than merging is the load-bearing part. buildOverlay omits
  // an empty field (empty = inherit), so a plain `{...listOverlay,
  // ...buildOverlay()}` would leave a key the operator just CLEARED in the form
  // still set from the list — the clear would silently not take. Dropping the
  // form's keys first makes the form's own "absent = inherit" semantics the
  // whole truth for the fields it owns.
  const formOverlay = (): DefValue => {
    const next: DefValue = { ...listOverlay };
    for (const key of FORM_OWNED_AGENT_KEYS) delete next[key];
    return { ...next, ...buildOverlay() };
  };

  // hydrateFormFrom pushes an overlay back into the form's hooks. Every
  // expression here is the same one the corresponding useState initialiser
  // uses, because the overlay and a def row are the same shape — so a
  // round-trip through the list lands the form exactly where reopening the
  // editor on that def would.
  const hydrateFormFrom = (ov: DefValue) => {
    setDescription(pickString(ov, "description"));
    setProvider(pickString(ov, "provider"));
    setModel(pickString(ov, "model"));
    setTier(pickString(ov, "tier"));
    setEffort(pickString(ov, "effort"));
    setSystemPrompt(pickString(ov, "system_prompt"));
    setCodeBody(pickString(ov, "code_body"));
    setTools(pickStringArray(ov, "tools").join(", "));
    setAgentSkills(pickStringArray(ov, "skills").join(", "));
    setAgentProviders(pickStringArray(ov, "providers").join(", "));
    setMaxTokens(pickNumberAsString(ov, "max_tokens"));
    setMaxContextTokens(pickNumberAsString(ov, "max_context_tokens"));
    setMaxIterations(pickNumberAsString(ov, "max_iterations"));
    setInternal(pickBool(ov, "internal"));
    setMemoryQuotaBytes(pickNumberAsString(ov, "memory_quota_bytes"));
    setMaxConcurrentChildren(pickNumberAsString(ov, "max_concurrent_children"));
    const scopes = pickStringArray(ov, "memory_scopes");
    setMemoryScopes({ agent: scopes.includes("agent"), user: scopes.includes("user") });
    setModelsByTier(pickModelsByTier(ov));
    setSampTemperature(pickNestedNumberAsString(ov, "sampling", "temperature"));
    setSampTopP(pickNestedNumberAsString(ov, "sampling", "top_p"));
    setSampTopK(pickNestedNumberAsString(ov, "sampling", "top_k"));
    setSampFrequencyPenalty(pickNestedNumberAsString(ov, "sampling", "frequency_penalty"));
    setSampPresencePenalty(pickNestedNumberAsString(ov, "sampling", "presence_penalty"));
    setSampSeed(pickNestedNumberAsString(ov, "sampling", "seed"));
    setSampStop(pickSamplingStop(ov).join(", "));
  };

  // Both guard on already being there. Without it, clicking the ACTIVE tab
  // pushes the other (stale) surface's state over the one being edited — type
  // in the form, click "Form", and the edits are replaced by the list's copy.
  const showList = () => {
    if (surface === "list") return;
    setListOverlay(formOverlay());
    setSurface("list");
  };

  const showForm = () => {
    if (surface === "form") return;
    hydrateFormFrom(listOverlay);
    setSurface("form");
  };

  const buildOverlay = (): Record<string, unknown> => {
    if (kind === "agent") {
      const ov: Record<string, unknown> = {};
      if (description.trim()) ov.description = description.trim();
      if (provider.trim()) ov.provider = provider.trim();
      if (model.trim()) ov.model = model.trim();
      if (tier.trim()) ov.tier = tier.trim();
      if (effort.trim()) ov.effort = effort.trim();
      // system_prompt is a freetext string — raw newlines preserved.
      // Omit when empty so the substrate keeps the parent / yaml value
      // instead of overwriting with "".
      if (systemPrompt.trim()) ov.system_prompt = systemPrompt;
      // code_body: raw source preserved verbatim (whitespace is
      // hash-significant). Omit when empty so a fork of an LLM agent
      // doesn't write a "" body.
      if (codeBody.trim()) ov.code_body = codeBody;
      const toolsList = parseCommaList(tools);
      if (toolsList.length > 0) ov.tools = toolsList;
      const sk = parseCommaList(agentSkills);
      if (sk.length > 0) ov.skills = sk;
      const provs = parseCommaList(agentProviders);
      if (provs.length > 0) ov.providers = provs;
      // Number fields: empty / "0" reads as "use default" — omit from
      // overlay so the substrate keeps the parent value (the
      // substrate's merge treats "missing" as "inherit" and "0" as
      // "explicit zero / inherit default").
      const intOrSkip = (s: string): number | null => {
        const t = s.trim();
        if (t === "") return null;
        const n = Number(t);
        return Number.isFinite(n) ? n : null;
      };
      const mt = intOrSkip(maxTokens);
      if (mt !== null && mt > 0) ov.max_tokens = mt;
      const mct = intOrSkip(maxContextTokens);
      if (mct !== null && mct > 0) ov.max_context_tokens = mct;
      const mi = intOrSkip(maxIterations);
      if (mi !== null && mi > 0) ov.max_iterations = mi;
      // Emitted only when TRUE, mirroring the substrate's one-way merge. Sending
      // `false` would be a no-op there, so omitting it keeps the request honest
      // about what it can actually change.
      if (internal) ov.internal = true;
      const mqb = intOrSkip(memoryQuotaBytes);
      if (mqb !== null && mqb > 0) ov.memory_quota_bytes = mqb;
      const mcc = intOrSkip(maxConcurrentChildren);
      if (mcc !== null && mcc > 0) ov.max_concurrent_children = mcc;
      // memory_scopes: only emit when at least one box is ticked.
      // Empty array would default-deny on the substrate side which is
      // probably not what the operator wants if they didn't touch the
      // checkboxes — omit instead so the parent value is preserved.
      const scopes: string[] = [];
      if (memoryScopes.agent) scopes.push("agent");
      if (memoryScopes.user) scopes.push("user");
      if (scopes.length > 0) ov.memory_scopes = scopes;
      // models: emit only the per-tier slots that have at least one
      // complete (provider+model) candidate. Empty per-tier lists are
      // dropped so the substrate keeps the library default for that
      // tier; partial rows were rejected by validateLocal already.
      const models: Record<string, ModelCandidate[]> = {};
      for (const slot of AGENT_TIER_SLOTS) {
        const cands = modelsByTier[slot]
          .map((c) => ({ provider: c.provider.trim(), model: c.model.trim() }))
          .filter((c) => c.provider && c.model);
        if (cands.length > 0) models[slot] = cands;
      }
      if (Object.keys(models).length > 0) ov.models = models;
      // sampling: emit only the fields the operator set. `num()` keeps an
      // explicit "0" (temperature 0.0 is deterministic — see the state
      // comment) and omits a blank field so the substrate inherits the
      // parent/agent default. top_k + seed are emitted as integers.
      const num = (s: string): number | null => {
        const t = s.trim();
        if (t === "") return null;
        const n = Number(t);
        return Number.isFinite(n) ? n : null;
      };
      const sampling: Record<string, unknown> = {};
      const tv = num(sampTemperature);
      if (tv !== null) sampling.temperature = tv;
      const pv = num(sampTopP);
      if (pv !== null) sampling.top_p = pv;
      const kv = num(sampTopK);
      if (kv !== null) sampling.top_k = kv;
      const fv = num(sampFrequencyPenalty);
      if (fv !== null) sampling.frequency_penalty = fv;
      const ppv = num(sampPresencePenalty);
      if (ppv !== null) sampling.presence_penalty = ppv;
      const sv = num(sampSeed);
      if (sv !== null) sampling.seed = sv;
      const stop = parseCommaList(sampStop);
      if (stop.length > 0) sampling.stop = stop;
      if (Object.keys(sampling).length > 0) ov.sampling = sampling;
      return ov;
    }
    if (kind === "skill") {
      const ov: Record<string, unknown> = { body: skillBody };
      if (description.trim()) ov.description = description.trim();
      const toolsList = parseCommaList(skillTools);
      if (toolsList.length > 0) ov.tools = toolsList;
      return ov;
    }
    // mcp-server
    if (mcpTransport === "stdio") {
      const env: Record<string, string> = {};
      mcpEnv.forEach(({ key, value }) => {
        const k = key.trim();
        if (k) env[k] = value;
      });
      const ov: Record<string, unknown> = {
        transport: "stdio",
        command: mcpCommand.trim(),
      };
      const args = parseCommaList(mcpArgs);
      if (args.length > 0) ov.args = args;
      if (Object.keys(env).length > 0) ov.env = env;
      if (description.trim()) ov.description = description.trim();
      return ov;
    }
    const headers: Record<string, string> = {};
    mcpHeaders.forEach(({ key, value }) => {
      const k = key.trim();
      if (k) headers[k] = value;
    });
    const ov: Record<string, unknown> = {
      transport: mcpTransport,
      url: mcpUrl.trim(),
    };
    if (description.trim()) ov.description = description.trim();
    if (Object.keys(headers).length > 0) ov.headers = headers;
    return ov;
  };

  const handleSubmit = async () => {
    const localErr = validateLocal();
    if (localErr) {
      setSubmitErr(editText(localErr, t));
      return;
    }
    setSubmitErr(null);
    setSubmitting(true);
    try {
      const substrateKind = kindToSubstrate(kind);
      // The surface on screen is what the operator means. In list mode the
      // form's hooks may be stale (they are only re-hydrated on switching
      // back), so taking buildOverlay() there would resurrect values the
      // operator cleared in the list.
      //
      // `description` is the exception: it lives in the identity row above
      // BOTH surfaces and is omitted from the list, so its input is applied
      // last either way.
      let overlay: Record<string, unknown>;
      if (kind !== "agent") {
        overlay = buildOverlay();
      } else {
        overlay = surface === "list" ? { ...listOverlay } : formOverlay();
        if (description.trim()) overlay.description = description.trim();
        else delete overlay.description;
      }
      let row: DefRow;
      if (mode === "create" || mode === "clone") {
        // Clone is a create under a new name — the operator bearer path, so it
        // may carry a wider `tools:` than the source (fork can't). The substrate
        // still bounds it by the caller's own tools.
        row = await data.createDef(substrateKind, name.trim(), overlay, promote);
      } else {
        // Pass the active def_id as parent_def_id so the fork hangs
        // off the right ancestor even when the substrate state has
        // raced ahead since the modal opened. Static-only forks omit
        // parent_def_id so the substrate's bootstrap-on-first-fork
        // mechanism (v0.8.22) auto-creates a v1 from yaml.
        const parentDefID =
          forkSource?.def_id && !forkSource.def_id.startsWith("static:")
            ? forkSource.def_id
            : undefined;
        // A hook removed in the editor must be sent as a clear, or the
        // fork inherits it back from the parent.
        if (kind === "agent") overlay = keepHookRemovals(forkSource?.definition, overlay);
        row = await data.forkDef(
          substrateKind,
          name.trim(),
          overlay,
          promote,
          parentDefID,
        );
      }
      onSaved(row);
    } catch (e) {
      setSubmitErr(errorText(e, (err) => editText(explainServerErrorOf(err), t)));
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <div className="modal-overlay" onClick={submitting ? undefined : onClose}>
      <div
        className="modal library-modal"
        onClick={(e) => e.stopPropagation()}
      >
        <h3>
          {title}
          {mode === "fork" && forkSource?.def_id?.startsWith("static:") && (
            <span
              className="library-modal-bootstrap-hint"
              title={t("edit.forksFromYamlTitle")}
            >
              {" "}{t("edit.forksFromYaml")}
            </span>
          )}
        </h3>

        <div className="library-form-row">
          <label htmlFor="lib-name">{t("edit.name")}</label>
          <input
            id="lib-name"
            type="text"
            value={name}
            onChange={(e) => setName(e.target.value)}
            disabled={mode === "fork" || submitting}
            placeholder="my-agent"
            autoFocus={mode === "create" || mode === "clone"}
          />
        </div>

        <div className="library-form-row">
          <label htmlFor="lib-desc">{t("edit.description")}</label>
          <input
            id="lib-desc"
            type="text"
            value={description}
            onChange={(e) => setDescription(e.target.value)}
            disabled={submitting}
            placeholder={t("edit.descriptionPlaceholder")}
          />
        </div>

        {kind === "agent" && (
          <div className="library-form-row library-surface-switch">
            <div className="library-surface-tabs" role="tablist" aria-label={t("edit.surface.label")}>
              <button
                type="button"
                role="tab"
                aria-selected={surface === "form"}
                className={surface === "form" ? "active" : ""}
                onClick={showForm}
                disabled={submitting}
              >
                {t("edit.surface.form")}
              </button>
              <button
                type="button"
                role="tab"
                aria-selected={surface === "list"}
                className={surface === "list" ? "active" : ""}
                onClick={showList}
                disabled={submitting}
              >
                {t("edit.surface.list")}
              </button>
            </div>
            <span className="library-modal-field-hint">
              {surface === "form"
                ? t("edit.surface.formHint")
                : t("edit.surface.listHint", { count: agentDefRegistry.fields.length - 1 })}
            </span>
          </div>
        )}

        {kind === "agent" && surface === "form" && (
          <AgentFields
            provider={provider}
            setProvider={setProvider}
            model={model}
            setModel={setModel}
            tier={tier}
            setTier={setTier}
            effort={effort}
            setEffort={setEffort}
            systemPrompt={systemPrompt}
            setSystemPrompt={setSystemPrompt}
            codeBody={codeBody}
            codeReadOnly={codeReadOnly === true}
            setCodeBody={setCodeBody}
            tools={tools}
            setTools={setTools}
            agentSkills={agentSkills}
            setAgentSkills={setAgentSkills}
            maxTokens={maxTokens}
            setMaxTokens={setMaxTokens}
            maxContextTokens={maxContextTokens}
            setMaxContextTokens={setMaxContextTokens}
            maxIterations={maxIterations}
            setMaxIterations={setMaxIterations}
            internal={internal}
            setInternal={setInternal}
            memoryQuotaBytes={memoryQuotaBytes}
            setMemoryQuotaBytes={setMemoryQuotaBytes}
            maxConcurrentChildren={maxConcurrentChildren}
            setMaxConcurrentChildren={setMaxConcurrentChildren}
            memoryScopes={memoryScopes}
            setMemoryScopes={setMemoryScopes}
            agentProviders={agentProviders}
            setAgentProviders={setAgentProviders}
            modelsByTier={modelsByTier}
            setModelsByTier={setModelsByTier}
            droppedCustomTiers={droppedCustomTiers}
            sampTemperature={sampTemperature}
            setSampTemperature={setSampTemperature}
            sampTopP={sampTopP}
            setSampTopP={setSampTopP}
            sampTopK={sampTopK}
            setSampTopK={setSampTopK}
            sampFrequencyPenalty={sampFrequencyPenalty}
            setSampFrequencyPenalty={setSampFrequencyPenalty}
            sampPresencePenalty={sampPresencePenalty}
            setSampPresencePenalty={setSampPresencePenalty}
            sampSeed={sampSeed}
            setSampSeed={setSampSeed}
            sampStop={sampStop}
            setSampStop={setSampStop}
            submitting={submitting}
          />
        )}

        {kind === "agent" && surface === "form" && (
          <AgentHooksFields
            value={listOverlay}
            setValue={setListOverlay}
            tools={parseCommaList(tools)}
            hookNames={hookNames}
            submitting={submitting}
          />
        )}

        {kind === "agent" && surface === "list" && (
          <div className="library-form-row">
            <FoldedFieldList
              registry={agentRegistry}
              value={listOverlay}
              onChange={setListOverlay}
              disabled={submitting}
              {...codeLock(codeReadOnly)}
              // description is rendered in the identity row above, on both
              // surfaces — a second control for it here would be two inputs
              // racing for one key.
              omitKeys={DESCRIPTION_OMIT}
            />
          </div>
        )}

        {kind === "skill" && (
          <SkillFields
            tools={skillTools}
            setTools={setSkillTools}
            body={skillBody}
            setBody={setSkillBody}
            submitting={submitting}
          />
        )}

        {kind === "mcp-server" && (
          <McpFields
            transport={mcpTransport}
            setTransport={setMcpTransport}
            url={mcpUrl}
            setUrl={setMcpUrl}
            headers={mcpHeaders}
            setHeaders={setMcpHeaders}
            command={mcpCommand}
            setCommand={setMcpCommand}
            args={mcpArgs}
            setArgs={setMcpArgs}
            env={mcpEnv}
            setEnv={setMcpEnv}
            stdioAllowed={stdioAllowed === true}
            submitting={submitting}
          />
        )}

        <div className="library-form-row library-form-row-checkbox">
          <label>
            <input
              type="checkbox"
              checked={promote}
              onChange={(e) => setPromote(e.target.checked)}
              disabled={submitting}
            />{" "}
            {t("edit.promote")}
          </label>
        </div>

        {submitErr && <div className="modal-err">{submitErr}</div>}

        <div className="modal-buttons">
          <button type="button" onClick={onClose} disabled={submitting}>
            {t("edit.cancel")}
          </button>
          <button
            type="button"
            className="primary"
            onClick={handleSubmit}
            disabled={submitting}
          >
            {submitting
              ? t("edit.saving")
              : mode === "create"
                ? t("edit.submit.create")
                : mode === "clone"
                  ? t("edit.submit.clone")
                  : t("edit.submit.fork")}
          </button>
        </div>
      </div>
    </div>
  );
}

// --- Per-flavor field clusters

interface AgentFieldsProps {
  provider: string;
  setProvider: (v: string) => void;
  model: string;
  setModel: (v: string) => void;
  tier: string;
  setTier: (v: string) => void;
  effort: string;
  setEffort: (v: string) => void;
  systemPrompt: string;
  setSystemPrompt: (v: string) => void;
  codeBody: string;
  codeReadOnly: boolean;
  setCodeBody: (v: string) => void;
  tools: string;
  setTools: (v: string) => void;
  agentSkills: string;
  setAgentSkills: (v: string) => void;
  maxTokens: string;
  setMaxTokens: (v: string) => void;
  maxContextTokens: string;
  setMaxContextTokens: (v: string) => void;
  maxIterations: string;
  setMaxIterations: (v: string) => void;
  internal: boolean;
  setInternal: (v: boolean) => void;
  memoryQuotaBytes: string;
  setMemoryQuotaBytes: (v: string) => void;
  maxConcurrentChildren: string;
  setMaxConcurrentChildren: (v: string) => void;
  memoryScopes: { agent: boolean; user: boolean };
  setMemoryScopes: (v: { agent: boolean; user: boolean }) => void;
  agentProviders: string;
  setAgentProviders: (v: string) => void;
  modelsByTier: Record<TierSlot, ModelCandidate[]>;
  setModelsByTier: (v: Record<TierSlot, ModelCandidate[]>) => void;
  droppedCustomTiers: string[];
  sampTemperature: string;
  setSampTemperature: (v: string) => void;
  sampTopP: string;
  setSampTopP: (v: string) => void;
  sampTopK: string;
  setSampTopK: (v: string) => void;
  sampFrequencyPenalty: string;
  setSampFrequencyPenalty: (v: string) => void;
  sampPresencePenalty: string;
  setSampPresencePenalty: (v: string) => void;
  sampSeed: string;
  setSampSeed: (v: string) => void;
  sampStop: string;
  setSampStop: (v: string) => void;
  submitting: boolean;
}

function AgentFields(props: AgentFieldsProps) {
  const t = useLibT();
  const addCandidate = (slot: TierSlot) => {
    props.setModelsByTier({
      ...props.modelsByTier,
      [slot]: [...props.modelsByTier[slot], { provider: "", model: "" }],
    });
  };
  const updateCandidate = (
    slot: TierSlot,
    i: number,
    patch: Partial<ModelCandidate>,
  ) => {
    const next = [...props.modelsByTier[slot]];
    next[i] = { ...next[i]!, ...patch };
    props.setModelsByTier({ ...props.modelsByTier, [slot]: next });
  };
  const removeCandidate = (slot: TierSlot, i: number) => {
    props.setModelsByTier({
      ...props.modelsByTier,
      [slot]: props.modelsByTier[slot].filter((_, idx) => idx !== i),
    });
  };

  return (
    <>
      {props.droppedCustomTiers.length > 0 && (
        // v0.11.7 — hoisted to the top of AgentFields so it's visible
        // before the operator scrolls. Burying it inside the models
        // grid (v0.11.6) meant an operator forking just to tweak
        // system_prompt would Save without ever seeing the warning.
        <div className="library-models-warning">
          {t.rich("edit.agent.customTiers", {
            count: props.droppedCustomTiers.length,
            tiers: <code>{props.droppedCustomTiers.join(", ")}</code>,
            models: <code>models</code>,
          })}
        </div>
      )}
      <div className="library-form-row library-form-row-quad">
        <label htmlFor="lib-provider">{t("edit.agent.provider")}</label>
        <input
          id="lib-provider"
          type="text"
          value={props.provider}
          onChange={(e) => props.setProvider(e.target.value)}
          disabled={props.submitting}
          placeholder="anthropic"
        />
        <label htmlFor="lib-model">{t("edit.agent.model")}</label>
        <input
          id="lib-model"
          type="text"
          value={props.model}
          onChange={(e) => props.setModel(e.target.value)}
          disabled={props.submitting}
          placeholder="claude-opus-4-7"
        />
      </div>
      <div className="library-form-row library-form-row-quad">
        <label htmlFor="lib-tier">{t("edit.agent.tier")}</label>
        <input
          id="lib-tier"
          type="text"
          value={props.tier}
          onChange={(e) => props.setTier(e.target.value)}
          disabled={props.submitting}
          placeholder="standard"
        />
        <label htmlFor="lib-effort">{t("edit.agent.effort")}</label>
        <input
          id="lib-effort"
          type="text"
          value={props.effort}
          onChange={(e) => props.setEffort(e.target.value)}
          disabled={props.submitting}
          placeholder="medium"
        />
      </div>

      <div className="library-form-row">
        <label htmlFor="lib-system-prompt">
          {t("edit.agent.systemPrompt")}
          <span className="library-modal-field-hint">
            {" "}{t("edit.agent.systemPromptHint")}
          </span>
        </label>
        <textarea
          id="lib-system-prompt"
          className="library-prompt-textarea mono"
          value={props.systemPrompt}
          onChange={(e) => props.setSystemPrompt(e.target.value)}
          disabled={props.submitting}
          rows={10}
          spellCheck={false}
          placeholder={t("edit.agent.systemPromptPlaceholder")}
        />
      </div>

      {props.provider.trim() === "code-js" && (
        <div className="library-form-row">
          <label htmlFor="lib-code-body">
            {t("edit.agent.codeBody")}
            <span className="library-modal-field-hint">
              {" "}{t("edit.agent.codeBodyHint")}
            </span>
          </label>
          <textarea
            id="lib-code-body"
            className="library-prompt-textarea mono"
            value={props.codeBody}
            onChange={(e) => props.setCodeBody(e.target.value)}
            disabled={props.submitting}
            readOnly={props.codeReadOnly}
            rows={14}
            spellCheck={false}
            placeholder={"function run(input) {\n  return { final_text: \"…\" };\n}"}
          />
          {props.codeReadOnly && <span className="library-modal-field-hint" role="note">{t("edit.agent.codeReadOnly")}</span>}
        </div>
      )}

      <div className="library-form-row">
        <label htmlFor="lib-tools">
          {t("edit.tools")}
          <span className="library-modal-field-hint">
            {" "}{t("edit.agent.toolsHint")}
          </span>
        </label>
        <input
          id="lib-tools"
          type="text"
          value={props.tools}
          onChange={(e) => props.setTools(e.target.value)}
          disabled={props.submitting}
          placeholder="Read, WebFetch, Memory, Channel"
        />
      </div>

      <div className="library-form-row">
        <label htmlFor="lib-skills">
          {t("edit.agent.skills")}
          <span className="library-modal-field-hint">
            {" "}
            {t.rich("edit.agent.skillsHint", { allowOnly: <code>doc/*</code>, denyAll: <code>-*</code> })}
          </span>
        </label>
        <input
          id="lib-skills"
          type="text"
          value={props.agentSkills}
          onChange={(e) => props.setAgentSkills(e.target.value)}
          disabled={props.submitting}
          placeholder="doc/*, -doc/secret"
        />
      </div>

      <div className="library-form-row library-form-row-quad">
        <label htmlFor="lib-max-tokens">max_tokens</label>
        <input
          id="lib-max-tokens"
          type="number"
          min="0"
          value={props.maxTokens}
          onChange={(e) => props.setMaxTokens(e.target.value)}
          disabled={props.submitting}
          placeholder={t("edit.agent.zeroDefault")}
        />
        <label htmlFor="lib-max-iterations">max_iterations</label>
        <input
          id="lib-max-iterations"
          type="number"
          min="0"
          value={props.maxIterations}
          onChange={(e) => props.setMaxIterations(e.target.value)}
          disabled={props.submitting}
          placeholder={t("edit.agent.zeroDefault")}
        />
      </div>

      <div className="library-form-row library-form-row-quad">
        <label htmlFor="lib-max-context-tokens">max_context_tokens</label>
        <input
          id="lib-max-context-tokens"
          type="number"
          min="0"
          value={props.maxContextTokens}
          onChange={(e) => props.setMaxContextTokens(e.target.value)}
          disabled={props.submitting}
          placeholder={t("edit.agent.zeroProviderDefault")}
        />
        <label htmlFor="lib-internal">internal</label>
        <div className="library-checkbox-group">
          <label>
            <input
              id="lib-internal"
              type="checkbox"
              checked={props.internal}
              onChange={(e) => props.setInternal(e.target.checked)}
              disabled={props.submitting}
            />{" "}
            {t("edit.agent.internalCheckbox")}
          </label>
        </div>
      </div>
      <p className="library-modal-field-hint">
        {t.rich("edit.agent.contextHint", {
          maxContext: <code>max_context_tokens</code>,
          numCtx: <code>num_ctx</code>,
          internal: <code>internal</code>,
        })}
      </p>

      <div className="library-form-row library-form-row-quad">
        <label htmlFor="lib-memory-quota">memory_quota_bytes</label>
        <input
          id="lib-memory-quota"
          type="number"
          min="0"
          value={props.memoryQuotaBytes}
          onChange={(e) => props.setMemoryQuotaBytes(e.target.value)}
          disabled={props.submitting}
          placeholder={t("edit.agent.zeroGlobalDefault")}
        />
        <label>memory_scopes</label>
        <div className="library-checkbox-group">
          <label>
            <input
              type="checkbox"
              checked={props.memoryScopes.agent}
              onChange={(e) =>
                props.setMemoryScopes({
                  ...props.memoryScopes,
                  agent: e.target.checked,
                })
              }
              disabled={props.submitting}
            />{" "}
            agent
          </label>
          <label>
            <input
              type="checkbox"
              checked={props.memoryScopes.user}
              onChange={(e) =>
                props.setMemoryScopes({
                  ...props.memoryScopes,
                  user: e.target.checked,
                })
              }
              disabled={props.submitting}
            />{" "}
            user
          </label>
        </div>
      </div>

      <div className="library-form-row">
        <label htmlFor="lib-max-concurrent-children">
          max_concurrent_children
          <span className="library-modal-field-hint">
            {" "}{t("edit.agent.maxChildrenHint", { n: RUNTIME_MAX_CONCURRENT_CHILDREN })}
          </span>
        </label>
        <input
          id="lib-max-concurrent-children"
          type="number"
          min="0"
          value={props.maxConcurrentChildren}
          onChange={(e) => props.setMaxConcurrentChildren(e.target.value)}
          disabled={props.submitting}
          placeholder={t("edit.agent.zeroDefault")}
        />
      </div>

      <div className="library-form-row">
        <label htmlFor="lib-providers">
          {t("edit.agent.providers")}
          <span className="library-modal-field-hint">
            {" "}{t("edit.agent.providersHint")}
          </span>
        </label>
        <input
          id="lib-providers"
          type="text"
          value={props.agentProviders}
          onChange={(e) => props.setAgentProviders(e.target.value)}
          disabled={props.submitting}
          placeholder="anthropic, openai, deepseek"
        />
      </div>

      <div className="library-form-row">
        <label>
          {t("edit.agent.models")}
          <span className="library-modal-field-hint">
            {" "}{t("edit.agent.modelsHint")}
          </span>
        </label>
        <div className="library-models-grid">
          {AGENT_TIER_SLOTS.map((slot) => (
            <div key={slot} className="library-models-tier-row">
              <div className="library-models-tier-header">
                <span className="library-models-tier-name">{slot}</span>
                <button
                  type="button"
                  className="library-schema-hint-toggle"
                  onClick={() => addCandidate(slot)}
                  disabled={props.submitting}
                >
                  {t("edit.agent.addCandidate")}
                </button>
              </div>
              {props.modelsByTier[slot].length === 0 && (
                <span className="library-modal-field-hint">
                  {t("edit.agent.inheritsDefault")}
                </span>
              )}
              {props.modelsByTier[slot].map((c, i) => (
                <div key={i} className="library-models-candidate-row">
                  <input
                    type="text"
                    placeholder={t("edit.agent.provider")}
                    value={c.provider}
                    onChange={(e) =>
                      updateCandidate(slot, i, { provider: e.target.value })
                    }
                    disabled={props.submitting}
                  />
                  <input
                    type="text"
                    placeholder={t("edit.agent.modelOrAlias")}
                    value={c.model}
                    onChange={(e) =>
                      updateCandidate(slot, i, { model: e.target.value })
                    }
                    disabled={props.submitting}
                  />
                  <button
                    type="button"
                    onClick={() => removeCandidate(slot, i)}
                    disabled={props.submitting}
                    title={t("edit.remove")}
                  >
                    ×
                  </button>
                </div>
              ))}
            </div>
          ))}
        </div>
      </div>

      <div className="library-form-row">
        <label>
          {t("edit.agent.sampling")}
          <span className="library-modal-field-hint">
            {" "}{t("edit.agent.samplingHint")}
          </span>
        </label>
      </div>
      <div className="library-form-row library-form-row-quad">
        <label htmlFor="lib-samp-temperature">temperature</label>
        <input
          id="lib-samp-temperature"
          type="number"
          step="0.1"
          value={props.sampTemperature}
          onChange={(e) => props.setSampTemperature(e.target.value)}
          disabled={props.submitting}
          placeholder={t("edit.agent.temperaturePlaceholder")}
        />
        <label htmlFor="lib-samp-top-p">top_p</label>
        <input
          id="lib-samp-top-p"
          type="number"
          step="0.05"
          value={props.sampTopP}
          onChange={(e) => props.setSampTopP(e.target.value)}
          disabled={props.submitting}
          placeholder="0–1"
        />
      </div>
      <div className="library-form-row library-form-row-quad">
        <label htmlFor="lib-samp-top-k">top_k</label>
        <input
          id="lib-samp-top-k"
          type="number"
          step="1"
          min="1"
          value={props.sampTopK}
          onChange={(e) => props.setSampTopK(e.target.value)}
          disabled={props.submitting}
          placeholder="≥1 (Anthropic/Gemini/Ollama)"
        />
        <label htmlFor="lib-samp-seed">seed</label>
        <input
          id="lib-samp-seed"
          type="number"
          step="1"
          value={props.sampSeed}
          onChange={(e) => props.setSampSeed(e.target.value)}
          disabled={props.submitting}
          placeholder={t("edit.agent.seedPlaceholder")}
        />
      </div>
      <div className="library-form-row library-form-row-quad">
        <label htmlFor="lib-samp-freq">frequency_penalty</label>
        <input
          id="lib-samp-freq"
          type="number"
          step="0.1"
          value={props.sampFrequencyPenalty}
          onChange={(e) => props.setSampFrequencyPenalty(e.target.value)}
          disabled={props.submitting}
          placeholder="-2–2 (OpenAI/DeepSeek)"
        />
        <label htmlFor="lib-samp-pres">presence_penalty</label>
        <input
          id="lib-samp-pres"
          type="number"
          step="0.1"
          value={props.sampPresencePenalty}
          onChange={(e) => props.setSampPresencePenalty(e.target.value)}
          disabled={props.submitting}
          placeholder="-2–2 (OpenAI/DeepSeek)"
        />
      </div>
      <div className="library-form-row">
        <label htmlFor="lib-samp-stop">
          stop
          <span className="library-modal-field-hint">
            {" "}{t("edit.agent.stopHint", { max: MAX_STOP_SEQUENCES })}
          </span>
        </label>
        <input
          id="lib-samp-stop"
          type="text"
          value={props.sampStop}
          onChange={(e) => props.setSampStop(e.target.value)}
          disabled={props.submitting}
          placeholder="END, \n\nHuman:"
        />
      </div>
    </>
  );
}

function SkillFields(props: {
  tools: string;
  setTools: (v: string) => void;
  body: string;
  setBody: (v: string) => void;
  submitting: boolean;
}) {
  const t = useLibT();
  return (
    <>
      <div className="library-form-row">
        <label htmlFor="lib-skill-tools">
          {t("edit.tools")}
          <span className="library-modal-field-hint">
            {" "}{t("edit.skill.toolsHint")}
          </span>
        </label>
        <input
          id="lib-skill-tools"
          type="text"
          value={props.tools}
          onChange={(e) => props.setTools(e.target.value)}
          disabled={props.submitting}
          placeholder="WebFetch, Read"
        />
      </div>
      <div className="library-form-row">
        <label htmlFor="lib-skill-body">{t("edit.skill.body")}</label>
        <textarea
          id="lib-skill-body"
          className="library-prompt-textarea mono"
          value={props.body}
          onChange={(e) => props.setBody(e.target.value)}
          disabled={props.submitting}
          rows={12}
          spellCheck={false}
          placeholder={t("edit.skill.bodyPlaceholder")}
        />
      </div>
    </>
  );
}

// KVGrid renders an editable key/value grid (used for both MCP http headers
// and stdio env). Empty rows are dropped at buildOverlay time.
function KVGrid(props: {
  label: string;
  rows: { key: string; value: string }[];
  setRows: (v: { key: string; value: string }[]) => void;
  keyPlaceholder: string;
  valuePlaceholder: string;
  submitting: boolean;
}) {
  const t = useLibT();
  const update = (i: number, patch: Partial<{ key: string; value: string }>) => {
    const next = [...props.rows];
    next[i] = { ...next[i]!, ...patch };
    props.setRows(next);
  };
  const add = () => props.setRows([...props.rows, { key: "", value: "" }]);
  const remove = (i: number) => {
    if (props.rows.length === 1) {
      props.setRows([{ key: "", value: "" }]);
      return;
    }
    props.setRows(props.rows.filter((_, idx) => idx !== i));
  };
  return (
    <div className="library-form-row">
      <label>
        {props.label}
        <button
          type="button"
          className="library-schema-hint-toggle"
          onClick={add}
          disabled={props.submitting}
        >
          {t("edit.mcp.addRow")}
        </button>
      </label>
      <div className="library-headers-grid">
        {props.rows.map((h, i) => (
          <div key={i} className="library-header-row">
            <input
              type="text"
              placeholder={props.keyPlaceholder}
              value={h.key}
              onChange={(e) => update(i, { key: e.target.value })}
              disabled={props.submitting}
            />
            <input
              type="text"
              placeholder={props.valuePlaceholder}
              value={h.value}
              onChange={(e) => update(i, { value: e.target.value })}
              disabled={props.submitting}
            />
            <button
              type="button"
              onClick={() => remove(i)}
              disabled={props.submitting}
              title={t("edit.remove")}
            >
              ×
            </button>
          </div>
        ))}
      </div>
    </div>
  );
}

function McpFields(props: {
  transport: "http" | "streamable-http" | "stdio";
  setTransport: (v: "http" | "streamable-http" | "stdio") => void;
  url: string;
  setUrl: (v: string) => void;
  headers: { key: string; value: string }[];
  setHeaders: (v: { key: string; value: string }[]) => void;
  command: string;
  setCommand: (v: string) => void;
  args: string;
  setArgs: (v: string) => void;
  env: { key: string; value: string }[];
  setEnv: (v: { key: string; value: string }[]) => void;
  stdioAllowed: boolean;
  submitting: boolean;
}) {
  const t = useLibT();
  const isStdio = props.transport === "stdio";
  return (
    <>
      <div className="library-form-row">
        <label>{t("edit.mcp.transport")}</label>
        <div className="library-radio-group">
          <label>
            <input
              type="radio"
              name="lib-mcp-transport"
              value="streamable-http"
              checked={props.transport === "streamable-http"}
              onChange={() => props.setTransport("streamable-http")}
              disabled={props.submitting}
            />{" "}
            streamable-http
          </label>
          <label>
            <input
              type="radio"
              name="lib-mcp-transport"
              value="http"
              checked={props.transport === "http"}
              onChange={() => props.setTransport("http")}
              disabled={props.submitting}
            />{" "}
            http
          </label>
          {props.stdioAllowed ? (
            <label>
              <input
                type="radio"
                name="lib-mcp-transport"
                value="stdio"
                checked={isStdio}
                onChange={() => props.setTransport("stdio")}
                disabled={props.submitting}
              />{" "}
              stdio
            </label>
          ) : (
            <span className="library-radio-note">
              {t("edit.mcp.stdioDisabled", { setting: ALLOW_DYNAMIC_STDIO })}
            </span>
          )}
        </div>
      </div>
      {isStdio ? (
        <>
          <div className="library-form-row">
            <label htmlFor="lib-mcp-command">
              {t("edit.mcp.command")}
              <span className="library-modal-field-hint">
                {" "}{t("edit.mcp.commandHint")}
              </span>
            </label>
            <input
              id="lib-mcp-command"
              type="text"
              value={props.command}
              onChange={(e) => props.setCommand(e.target.value)}
              disabled={props.submitting}
              placeholder="npx"
            />
          </div>
          <div className="library-form-row">
            <label htmlFor="lib-mcp-args">
              {t("edit.mcp.args")}
              <span className="library-modal-field-hint"> {t("edit.mcp.commaSeparated")}</span>
            </label>
            <input
              id="lib-mcp-args"
              type="text"
              value={props.args}
              onChange={(e) => props.setArgs(e.target.value)}
              disabled={props.submitting}
              placeholder="-y, @scope/server, ${LOOMCYCLE_ROOT}"
            />
          </div>
          <KVGrid
            label={t("edit.mcp.env")}
            rows={props.env}
            setRows={props.setEnv}
            keyPlaceholder="ENV_NAME"
            valuePlaceholder={t("edit.mcp.valueExample", { example: "${LOOMCYCLE_X_TOKEN}" })}
            submitting={props.submitting}
          />
        </>
      ) : (
        <>
          <div className="library-form-row">
            <label htmlFor="lib-mcp-url">{t("edit.mcp.url")}</label>
            <input
              id="lib-mcp-url"
              type="text"
              value={props.url}
              onChange={(e) => props.setUrl(e.target.value)}
              disabled={props.submitting}
              placeholder="https://n8n.example.com/mcp"
            />
          </div>
          <KVGrid
            label={t("edit.mcp.headers")}
            rows={props.headers}
            setRows={props.setHeaders}
            keyPlaceholder={t("edit.mcp.headerName")}
            valuePlaceholder={t("edit.mcp.valueExample", { example: "Bearer ${LOOMCYCLE_X_TOKEN}" })}
            submitting={props.submitting}
          />
        </>
      )}
    </>
  );
}

// --- Helpers

function kindToSubstrate(k: ModalKind): SubstrateKind {
  switch (k) {
    case "agent":
      return "agentdef";
    case "skill":
      return "skilldef";
    case "mcp-server":
      return "mcpserverdef";
  }
}

function pickString(def: unknown, key: string): string {
  if (!def || typeof def !== "object") return "";
  const v = (def as Record<string, unknown>)[key];
  return typeof v === "string" ? v : "";
}

// suggestCloneName derives an editable starting name for a clone: "<src>-copy"
// (keeping any "/"-group prefix, e.g. chat/medium -> chat/medium-copy). Empty
// source -> empty (the user must name it).
function suggestCloneName(src: string | undefined): string {
  const s = (src ?? "").trim();
  return s ? `${s}-copy` : "";
}

function pickStringArray(def: unknown, key: string): string[] {
  if (!def || typeof def !== "object") return [];
  const v = (def as Record<string, unknown>)[key];
  if (!Array.isArray(v)) return [];
  return v.filter((x): x is string => typeof x === "string");
}

function pickStringMap(def: unknown, key: string): Record<string, string> {
  if (!def || typeof def !== "object") return {};
  const v = (def as Record<string, unknown>)[key];
  if (!v || typeof v !== "object" || Array.isArray(v)) return {};
  const out: Record<string, string> = {};
  for (const [k, val] of Object.entries(v as Record<string, unknown>)) {
    if (typeof val === "string") out[k] = val;
  }
  return out;
}

// pickNumberAsString reads a numeric field for pre-fill. Returns "" for
// unset / non-numeric so the <input type="number"> stays empty (which
// the operator reads as "use default" — matches the placeholder text).
function pickNumberAsString(def: unknown, key: string): string {
  if (!def || typeof def !== "object") return "";
  const v = (def as Record<string, unknown>)[key];
  if (typeof v === "number" && Number.isFinite(v)) return String(v);
  return "";
}

// pickModelsByTier reads the agent's `models` map and projects it onto
// the three fixed tier slots the modal renders. Tier names outside
// "low"/"middle"/"high" in the source are silently dropped — the
// operator who needs custom tier names can still edit them via yaml.
// pickBool reads a boolean overlay field. Absent or non-boolean reads as false,
// which matches how the substrate treats an unset `internal`.
function pickBool(def: unknown, key: string): boolean {
  if (!def || typeof def !== "object") return false;
  return (def as Record<string, unknown>)[key] === true;
}

function pickModelsByTier(def: unknown): Record<TierSlot, ModelCandidate[]> {
  const out: Record<TierSlot, ModelCandidate[]> = {
    low: [],
    middle: [],
    high: [],
  };
  if (!def || typeof def !== "object") return out;
  const v = (def as Record<string, unknown>)["models"];
  if (!v || typeof v !== "object" || Array.isArray(v)) return out;
  for (const slot of AGENT_TIER_SLOTS) {
    const arr = (v as Record<string, unknown>)[slot];
    if (!Array.isArray(arr)) continue;
    const cands: ModelCandidate[] = [];
    for (const item of arr) {
      if (!item || typeof item !== "object") continue;
      const p = (item as Record<string, unknown>)["provider"];
      const m = (item as Record<string, unknown>)["model"];
      if (typeof p === "string" && typeof m === "string") {
        cands.push({ provider: p, model: m });
      }
    }
    out[slot] = cands;
  }
  return out;
}

// pickCustomTierNames returns tier names present in the source's
// `models` map that AREN'T in the three fixed slots the modal renders.
// Used to surface a warning before the operator submits a fork that
// would otherwise silently drop those tiers (the substrate's overlay
// merge does a full replacement of `models`).
function pickCustomTierNames(def: unknown): string[] {
  if (!def || typeof def !== "object") return [];
  const v = (def as Record<string, unknown>)["models"];
  if (!v || typeof v !== "object" || Array.isArray(v)) return [];
  const out: string[] = [];
  const fixed = new Set<string>(AGENT_TIER_SLOTS);
  for (const key of Object.keys(v as Record<string, unknown>)) {
    if (!fixed.has(key)) out.push(key);
  }
  return out;
}

// The overlay keys the FORM surface owns — exactly what buildOverlay() emits
// for an agent, and exactly what hydrateFormFrom() reads back.
//
// It is load-bearing rather than documentary: switching Form → List DELETES
// these keys before merging the form's values in, so a field the operator
// CLEARED in the form actually clears instead of surviving from the list. A key
// missing here would therefore be silently un-clearable.
//
// `max_context_tokens` and `internal` were absent from the set this replaces,
// which drove the wrong shadow-warning on the old raw-overlay box. The
// registry test pins every entry against @loomcycle/def-fields, so the set
// cannot drift out of the list's coverage again.
export const FORM_OWNED_AGENT_KEYS: readonly string[] = [
  "description",
  "provider",
  "model",
  "tier",
  "effort",
  "system_prompt",
  "code_body",
  "tools",
  "skills",
  "providers",
  "max_tokens",
  "max_context_tokens",
  "max_iterations",
  "internal",
  "memory_quota_bytes",
  "max_concurrent_children",
  "memory_scopes",
  "models",
  "sampling",
];

// Frozen module constant so the prop identity is stable across renders — an
// inline array would rebuild the list's omit set on every keystroke.
const DESCRIPTION_OMIT: readonly string[] = ["description"];

// sourceOverlay lifts a def row into the sparse overlay the List edits: every
// key the source carries except the server-set / derived ones. Unlike the
// per-key subtraction the raw overlay box used, it keeps the FORM's keys too —
// both surfaces edit one overlay, so the list must open showing what the def
// actually has, including the fields the form also renders.
export function sourceOverlay(def: unknown): DefValue {
  const out: DefValue = {};
  if (!def || typeof def !== "object") return out;
  for (const [key, value] of Object.entries(def as Record<string, unknown>)) {
    if (NON_OVERLAY_KEYS.has(key)) continue;
    if (value === undefined || value === null) continue;
    if (isEmptyBlock(value)) continue;
    out[key] = value;
  }
  return out;
}

// isEmptyBlock reports a nested block that carries no setting — `channels: {}`,
// `interruption: {}`, `sampling: {}`. A static agent's serialized definition
// materialises these whether or not the operator wrote them, so keeping them
// would count as "set" on the group badge, auto-open a group nobody configured,
// and — worse — write the empty block into a fork's overlay on save.
//
// Deliberately objects ONLY. An empty ARRAY is a real setting the substrate
// distinguishes: `tools: []` grants zero tools, which is emphatically not the
// same as inheriting the parent's. Empty scalars stay too — 0 / false / "" are
// values, which is the whole point of the sparse overlay.
function isEmptyBlock(value: unknown): boolean {
  return (
    typeof value === "object" &&
    value !== null &&
    !Array.isArray(value) &&
    Object.keys(value as Record<string, unknown>).length === 0
  );
}

// Server-set / immutable / derived keys that are NOT operator overlay
// fields — excluded from the "inherited unknown keys" hint so we don't
// suggest re-typing def_id/version/etc.
const NON_OVERLAY_KEYS = new Set<string>([
  "name",
  "def_id",
  "version",
  "parent_def_id",
  "created_at",
  "created_by_agent_id",
  "created_by_run_id",
  "bootstrapped_from_static",
  "content_sha256",
  "retired",
  "system_prompt_base", // derived: pre-skill-bake snapshot
]);

// pickNestedNumberAsString reads def[parent][key] for sampling pre-fill.
// Returns "" for unset/non-numeric; returns "0" for an explicit 0 (the
// 0-vs-unset distinction the substrate's pointer fields preserve).
function pickNestedNumberAsString(
  def: unknown,
  parent: string,
  key: string,
): string {
  if (!def || typeof def !== "object") return "";
  const p = (def as Record<string, unknown>)[parent];
  if (!p || typeof p !== "object" || Array.isArray(p)) return "";
  const v = (p as Record<string, unknown>)[key];
  if (typeof v === "number" && Number.isFinite(v)) return String(v);
  return "";
}

// pickSamplingStop reads def.sampling.stop as a string[].
function pickSamplingStop(def: unknown): string[] {
  if (!def || typeof def !== "object") return [];
  const s = (def as Record<string, unknown>)["sampling"];
  if (!s || typeof s !== "object" || Array.isArray(s)) return [];
  const stop = (s as Record<string, unknown>)["stop"];
  if (!Array.isArray(stop)) return [];
  return stop.filter((x): x is string => typeof x === "string");
}

// validateAgentOverlay range-checks an agent overlay coming off the LIST
// surface. It reuses the same rules as the form's checks so the two surfaces
// refuse the same values; the list's controls carry min/max, but a browser's
// number input is an affordance, not a guard — a pasted value reaches state.
// hooksProblem names the first hook entry the runtime would refuse, with where
// it is, so the save stops beside the fix instead of on a server error.
// The entry's own problem is def-fields' wording (English in def-fields 0.5.0),
// carried as a value; only the "where" around it is this package's.
export function hooksProblemOf(ov: DefValue): EditMessage | null {
  for (const [event, list] of Object.entries(asEventHooks(ov.hooks))) {
    for (const e of list) {
      const p = entryProblem(e);
      if (p) return { key: "edit.problem.hook", vars: { event, problem: p } };
    }
  }
  for (const [tool, ev] of Object.entries(asToolHooks(ov.tool_hooks))) {
    for (const [event, list] of Object.entries(ev)) {
      for (const e of list) {
        const p = entryProblem(e);
        if (p) return { key: "edit.problem.toolHook", vars: { tool, event, problem: p } };
      }
    }
  }
  return null;
}

/** hooksProblem is hooksProblemOf in English. */
export function hooksProblem(ov: DefValue): string | null {
  const p = hooksProblemOf(ov);
  return p ? editText(p) : null;
}

// AgentHooksFields is the form surface's hooks section. Hooks are not form-owned
// keys: they are edited in the shared overlay directly, so the two surfaces can
// never disagree about them.
function AgentHooksFields({
  value, setValue, tools, hookNames, submitting,
}: {
  value: DefValue;
  setValue: (v: DefValue) => void;
  tools: string[];
  hookNames: string[];
  submitting: boolean;
}) {
  const setKey = (key: string, v: unknown) => {
    const next = { ...value };
    if (v === undefined) delete next[key];
    else next[key] = v;
    setValue(next);
  };
  const t = useLibT();
  return (
    <>
      <div className="library-form-row">
        <label>{t("edit.agent.hooks")}</label>
        <div className="loomcycle-def-fields library-hooks-control">
          <HookEventsControl value={value.hooks} events={AGENT_HOOK_EVENTS} hookNames={hookNames}
            disabled={submitting} onChange={(v) => setKey("hooks", v)} />
        </div>
      </div>
      <div className="library-form-row">
        <label>{t("edit.agent.toolHooks")}</label>
        <div className="loomcycle-def-fields library-hooks-control">
          <ToolHooksControl value={value.tool_hooks} tools={tools} hookNames={hookNames}
            disabled={submitting} onChange={(v) => setKey("tool_hooks", v)} />
        </div>
      </div>
    </>
  );
}

function validateAgentOverlay(ov: DefValue): EditMessage | null {
  const ints: string[] = [
    "max_tokens",
    "max_context_tokens",
    "max_iterations",
    "memory_quota_bytes",
    "max_concurrent_children",
  ];
  for (const key of ints) {
    const raw = pickNumberAsString(ov, key);
    if (raw.trim() === "") continue;
    const n = Number(raw);
    if (!Number.isFinite(n) || n < 0 || !Number.isInteger(n)) {
      return { key: "edit.problem.nonNegativeInteger", vars: { field: key, value: raw } };
    }
  }
  if (pickString(ov, "provider") === "code-js" && !pickString(ov, "code_body").trim()) {
    return { key: "edit.problem.codeBodyRequired" };
  }
  return validateSampling({
    temperature: pickNestedNumberAsString(ov, "sampling", "temperature"),
    top_p: pickNestedNumberAsString(ov, "sampling", "top_p"),
    top_k: pickNestedNumberAsString(ov, "sampling", "top_k"),
    frequency_penalty: pickNestedNumberAsString(ov, "sampling", "frequency_penalty"),
    presence_penalty: pickNestedNumberAsString(ov, "sampling", "presence_penalty"),
    seed: pickNestedNumberAsString(ov, "sampling", "seed"),
    stop: pickSamplingStop(ov).join(", "),
  });
}

// validateSampling mirrors config.Sampling.Validate() for per-field
// client-side messages. Blank = unset (skipped); "0" is a real value.
// Returns null when all set fields are in range.
function validateSampling(v: {
  temperature: string;
  top_p: string;
  top_k: string;
  frequency_penalty: string;
  presence_penalty: string;
  seed: string;
  stop: string;
}): EditMessage | null {
  const range = (
    raw: string,
    label: string,
    lo: number,
    hi: number,
  ): EditMessage | null => {
    const t = raw.trim();
    if (t === "") return null;
    const n = Number(t);
    if (!Number.isFinite(n)) return { key: "edit.problem.notNumber", vars: { field: label, value: raw } };
    if (n < lo || n > hi) return { key: "edit.problem.outOfRange", vars: { field: label, min: lo, max: hi } };
    return null;
  };
  const intMin = (
    raw: string,
    label: string,
    lo: number,
  ): EditMessage | null => {
    const t = raw.trim();
    if (t === "") return null;
    const n = Number(t);
    if (!Number.isInteger(n)) return { key: "edit.problem.notInteger", vars: { field: label, value: raw } };
    if (n < lo) return { key: "edit.problem.belowMin", vars: { field: label, min: lo } };
    return null;
  };
  return (
    range(v.temperature, "temperature", 0, 2) ??
    range(v.top_p, "top_p", 0, 1) ??
    intMin(v.top_k, "top_k", 1) ??
    range(v.frequency_penalty, "frequency_penalty", -2, 2) ??
    range(v.presence_penalty, "presence_penalty", -2, 2) ??
    (v.seed.trim() === "" || Number.isInteger(Number(v.seed))
      ? null
      : { key: "edit.problem.notInteger", vars: { field: "seed", value: v.seed } }) ??
    (parseCommaList(v.stop).length > MAX_STOP_SEQUENCES
      ? { key: "edit.problem.tooManyStops", vars: { count: MAX_STOP_SEQUENCES } }
      : null)
  );
}

// parseCommaList splits a comma-separated string into trimmed,
// non-empty entries. Handles whitespace + trailing commas + duplicate
// spaces. Used for tools, skills, and providers.
function parseCommaList(s: string): string[] {
  return s
    .split(",")
    .map((t) => t.trim())
    .filter((t) => t.length > 0);
}

// explainServerErrorOf unwraps the jsonFetch thrown-Error message —
// `<status> <statusText>: {"code":"tool_refused","error":"...","tool":"X"}`
// — and maps the inner human-text to a friendlier message via substring
// matching. Falls back to the raw text when the pattern doesn't match.
//
// Pattern-matching the text (instead of a discrete `code` field) is the
// pragmatic choice: the substrate tools deliberately surface human text
// today (internal/tools/builtin/agentdef.go etc. use errResult(string));
// matching on stable substrings ("matches a static cfg.", "not allowed",
// etc.) keeps the UI useful without forcing a substrate-side error-code
// taxonomy redesign.

// The operator settings the messages name: identifiers, passed as values so
// no translation can alter them.
const ALLOW_DYNAMIC_STDIO = "LOOMCYCLE_MCP_ALLOW_DYNAMIC_STDIO=1";
const HOST_ALLOWLIST = "LOOMCYCLE_HTTP_HOST_ALLOWLIST";

/** A catalog message for a refusal
 *  it recognizes, else the runtime's own text (data, shown as it came). */
export function explainServerErrorOf(e: unknown): EditMessage {
  const raw = e instanceof Error ? e.message : String(e);
  // jsonFetch throws "<status> <statusText>: <body>"; pull the JSON body
  const jsonIdx = raw.indexOf("{");
  let innerText = raw;
  if (jsonIdx >= 0) {
    const jsonPart = raw.slice(jsonIdx);
    try {
      const parsed = JSON.parse(jsonPart);
      if (parsed && typeof parsed.error === "string") {
        innerText = parsed.error;
      }
    } catch {
      // Body wasn't JSON or was truncated; fall through with raw.
    }
  }
  // Substring patterns surfaced by the substrate tools (verified
  // against internal/tools/builtin/{agentdef,skilldef,mcpserverdef}.go).
  // The static-name refusal phrasing differs per substrate — agentdef
  // says "matches a static cfg.Agents entry", mcpserverdef says
  // "matches a static cfg.MCPServers entry", and skilldef says
  // "matches a static SKILL.md entry". Cover all three.
  if (
    innerText.includes("matches a static cfg.") ||
    innerText.includes("matches a static SKILL.md entry")
  ) {
    return { key: "edit.server.staticName" };
  }
  // Fork-with-no-parent surfaces internal env var names + path text
  // ("LOOMCYCLE_SKILLS_ROOT unset", "static cfg.Agents entry") in the
  // raw fallback. Catch it explicitly so operators see Create vs Edit
  // guidance instead of a confusing config dump.
  if (innerText.includes("has neither a DB version nor a static")) {
    return { key: "edit.server.noVersion" };
  }
  if (innerText.includes("not configured (no Store backend)")) {
    return { key: "edit.server.noStore" };
  }
  if (innerText.includes("not configured (no Config")) {
    return { key: "edit.server.noConfig" };
  }
  if (innerText.includes("not allowed for dynamic registration")) {
    return { key: "edit.server.stdioNotAllowed", vars: { setting: ALLOW_DYNAMIC_STDIO } };
  }
  if (innerText.includes("tools") && innerText.includes("widen")) {
    return { key: "edit.server.toolsWiden" };
  }
  if (innerText.includes("body is required") || innerText.includes("empty")) {
    return { key: "edit.server.emptyBody" };
  }
  if (innerText.includes("not a valid http")) {
    return { key: "edit.problem.urlInvalid" };
  }
  if (innerText.includes("not in") && innerText.includes("HOST_ALLOWLIST")) {
    return { key: "edit.server.hostNotAllowed", vars: { setting: HOST_ALLOWLIST } };
  }
  if (innerText.includes("missing required field")) {
    return { text: innerText };
  }
  // Fallback — surface the raw inner text from the substrate tool.
  return { text: innerText || raw };
}

// withOptions is a registry whose top-level string-list `key` offers `names`
// as suggestions (FieldSpec.options); the registry itself when there are none.
export function withOptions(reg: DefRegistry, key: string, names: readonly string[]): DefRegistry {
  if (names.length === 0) return reg;
  return {
    ...reg,
    fields: reg.fields.map((f) => (f.key === key && f.type === "string-list" ? { ...f, options: names } : f)),
  };
}
