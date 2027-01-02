// Package hooks implements the v0.7.x tool-use hook seam: external apps
// register HTTP-webhook callbacks against (agent, tool, phase) selectors,
// and the agent loop invokes them around tool dispatch so the hook can
// rewrite the input, short-circuit with a synthetic result, or rewrite
// the post-tool result.
//
// Trust model:
//
//   - Hooks run AFTER the policy layer (tools / allowed_hosts).
//     They may narrow the call further (deny / rewrite) but cannot widen
//     past what the operator's static config permits. This is a
//     non-negotiable invariant of the seam.
//   - Hooks cannot tear down the agent run. The worst they can do is
//     short-circuit one tool call with a synthetic IsError result.
//   - Webhook callbacks include agent_id and user_id for correlation but
//     do NOT include the agent's prompt or message history.
package hooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Phase discriminates pre- vs post-tool-use hooks.
type Phase string

const (
	// PhasePre runs before the tool dispatcher. The hook can rewrite
	// the input the tool sees or short-circuit the call with a synthetic
	// result that the model receives in lieu of running the tool.
	PhasePre Phase = "pre"
	// PhasePost runs after the tool dispatcher. The hook receives the
	// real tool result and can rewrite it before the loop emits the
	// EventToolResult and appends the user-turn content block.
	PhasePost Phase = "post"
	// PhasePostFailure runs after a tool FAILS, before the post chain, with
	// the failure's structured classification in the payload. A post hook
	// still sees failures too (it always has); this phase is for a hook that
	// only cares about them.
	PhasePostFailure Phase = "post_failure"
	// PhaseAgentStart runs once per run, after the prompt is composed and
	// before the first model call. The hook may deny the run or add context
	// to its prompt.
	PhaseAgentStart Phase = "agent_start"
	// PhaseAgentStop runs each time the model finishes an answer, before the
	// run ends (or parks). The hook may let it finish, block it (the reason is
	// sent back as a user turn and the model tries again), or hold it for a
	// person's verdict.
	PhaseAgentStop Phase = "agent_stop"
	// PhaseSubagentStart runs in the parent when it is about to start a
	// sub-agent (the Agent tool). The hook may deny the child — the parent's
	// call gets the reason — or add context to the child's prompt.
	PhaseSubagentStart Phase = "subagent_start"
	// PhaseSubagentStop runs in the parent after a sub-agent finished, before
	// its result reaches the parent. The hook may deny the result (the parent
	// gets the reason as an error, and may retry) or add context to it. Sending
	// the child back to revise is agent_stop's, on the child.
	PhaseSubagentStop Phase = "subagent_stop"
	// PhasePreCompact runs before a compaction summarizes the conversation. The
	// hook may deny it.
	PhasePreCompact Phase = "pre_compact"
	// PhasePostCompact reports a compaction that happened. Observe only.
	PhasePostCompact Phase = "post_compact"
	// PhaseRunEnd reports how a run ended, whatever the outcome. Observe only.
	PhaseRunEnd Phase = "run_end"
	// PhaseChannelPublish runs on each message published to a channel that
	// carries hooks, whoever published it, before any reader can see it. The
	// hook releases the message (as it is, or with a rewritten body), drops it,
	// or holds it for a person's decision. It is a channel's event: an agent,
	// a team or a run cannot attach it.
	PhaseChannelPublish Phase = "channel_publish"
)

// IsChannelPhase reports whether hooks of this phase decide on a channel
// message rather than on something a run does.
func IsChannelPhase(p Phase) bool { return p == PhaseChannelPublish }

// IsObservePhase reports whether hooks of this phase only report: their
// result is ignored.
func IsObservePhase(p Phase) bool { return p == PhasePostCompact || p == PhaseRunEnd }

// IsToolPhase reports whether hooks of this phase wrap a tool call. The
// others are about the run itself, and are selected by agent only.
func IsToolPhase(p Phase) bool {
	return p == PhasePre || p == PhasePost || p == PhasePostFailure
}

// FailMode controls how the dispatcher treats webhook errors and timeouts.
type FailMode string

const (
	// FailOpen: webhook timeout / 5xx / network error → original input
	// or result passes through unchanged. Default. Right for
	// telemetry-shaped hooks where the hook should never block tool
	// dispatch when the registering app is down.
	FailOpen FailMode = "open"
	// FailClosed: webhook timeout / 5xx / network error → tool fails
	// with IsError=true. Right for security-shaped hooks (injection
	// scanners) where a down hook would let bypassed payloads through.
	FailClosed FailMode = "closed"
)

// Hook is one hook in a run's chain: a webhook or a code-js body, the event it
// answers, and how it fails. A run's hooks are resolved when it starts, from the
// definitions that name them (see Set); (Owner, Name) identifies one within the
// chain.
//
// Filtering: a hook fires when its Tools glob list matches the dispatched tool's
// name (and its Agents glob list the running agent's). Empty/nil means "match
// all". Glob syntax is exact match or trailing-* prefix glob (e.g.
// "mcp__jobs__*"). No regex, no middle wildcards.
type Hook struct {
	ID string `json:"id"`
	// Tenant owns the definition the hook came from; "" = the shared tenant.
	Tenant string `json:"tenant"`
	// OperatorConfig: the hook is an inline webhook in the operator's static
	// config (a yaml agent's or channel's hooks). Only such a hook dials
	// without the private-address guard, since it is commonly a localhost
	// sidecar the operator runs. Every other webhook — a tenant's, a run
	// request's additions, a runtime definition's even in the shared tenant,
	// and any stored HookDef, even one a yaml agent names by ref — goes
	// through the guard. Set only by Resolve; never carried on the wire, so
	// it cannot be claimed.
	OperatorConfig bool `json:"-"`
	// Owner says where the hook came from — "agent:<name>" for a hook an
	// AgentDef carries — and is sent in the payload as `owner`. (Owner, Name)
	// names the hook in hook_decision events.
	Owner       string   `json:"owner"`
	Name        string   `json:"name"`
	Phase       Phase    `json:"phase"`
	Agents      []string `json:"agents"` // exact or "prefix*"; empty = ["*"]
	Tools       []string `json:"tools"`  // exact or "prefix*"; empty = ["*"]
	CallbackURL string   `json:"callback_url"`
	// Headers are sent with every call to CallbackURL. A value may name a
	// credential ($cred:<name>), resolved for the run at call time, so a secret
	// the callback needs lives in the credential store, not the definition.
	Headers map[string]string `json:"headers,omitempty"`
	// SigningSecret is the credential reference ($cred:<name>) that signs each
	// call, from a HookDef's body.signing_secret; "" = unsigned. Only a HookDef
	// carries one: an inline webhook has no such field.
	SigningSecret string `json:"signing_secret,omitempty"`
	// RootMetadataKeys are the keys of the root run's metadata each call
	// carries (RunContext.RootMetadata).
	RootMetadataKeys []string      `json:"root_metadata_keys,omitempty"`
	FailMode         FailMode      `json:"fail_mode"` // "open" (default) | "closed"
	TimeoutMs        int           `json:"timeout_ms"`
	Timeout          time.Duration `json:"-"` // resolved when added to a Set
	// RegisteredAt is when the hook was added to its Set.
	RegisteredAt time.Time `json:"registered_at"`
	// DefID is the HookDef version the hook was resolved from; "" for an inline
	// webhook.
	DefID string `json:"def_id,omitempty"`
	// WidenPermitted lets a pre hook's allow_hosts take effect. Decided when the
	// run's hooks are resolved: the operator's hooks.permit_host_widen names it
	// ([tenant:]name) AND it came from an operator-authored definition. A hook a
	// run request adds, or one an agent's own definition carries, never widens.
	WidenPermitted bool `json:"widen_permitted,omitempty"`
	// Code is a code-js hook body: JavaScript defining a top-level
	// hook(ev) function that returns the decision. A hook has exactly one
	// body — CallbackURL or Code. A code body runs in-process in the code-js
	// sandbox, with Interruption as its only tool (see CodeRunner).
	Code string `json:"code,omitempty"`
}

// IsCode reports whether the hook's body is code-js rather than a webhook.
func (h *Hook) IsCode() bool { return h.Code != "" }

// Matches returns true when this hook's selector matches the given
// (agent, tool, phase). Empty selector lists match anything.
func (h *Hook) Matches(agent, tool string, phase Phase) bool {
	if h.Phase != phase {
		return false
	}
	if !globsMatch(h.Agents, agent) {
		return false
	}
	if !globsMatch(h.Tools, tool) {
		return false
	}
	return true
}

// RunContext places a hook call in its run: which run, which run spawned it,
// and which loop iteration the tool call belongs to. Without it a hook could
// not correlate the calls of one run, tell a sub-agent's call from its
// parent's, or tell a retried call from the first one.
type RunContext struct {
	RunID       string `json:"run_id,omitempty"`
	ParentRunID string `json:"parent_run_id,omitempty"`
	// RootRunID is the run at the top of the tree, the run itself when nothing
	// spawned it; absent when it cannot be told.
	RootRunID string `json:"root_run_id,omitempty"`
	Iteration int    `json:"iteration"`
	// RootMetadata is the keys of the root run's metadata this hook lists
	// (root_metadata_keys): always an object for a hook that lists some, "{}"
	// when the root run has none of them, and absent for any other hook. Set
	// per hook by the dispatcher (stampRoot).
	RootMetadata json.RawMessage `json:"root_metadata,omitempty"`
}

// PreHookCall is the JSON payload sent to a Pre webhook.
type PreHookCall struct {
	Phase    Phase  `json:"phase"`
	Owner    string `json:"owner"`
	HookName string `json:"hook_name"`
	// DeliveryID identifies this delivery of a signed hook (a HookDef with a
	// signing_secret); absent on an unsigned call. It is inside the signed
	// body, so a receiver dedupes on it — never on the X-Loomcycle-Delivery
	// header, which is an unsigned copy a replayer can change.
	DeliveryID string `json:"delivery_id,omitempty"`
	Agent      string `json:"agent"`
	UserID     string `json:"user_id,omitempty"`
	AgentID    string `json:"agent_id,omitempty"`
	RunContext
	ToolCall ToolCall `json:"tool_call"`
}

// PreHookResult is the response a Pre webhook returns. Fields can be set
// independently:
//   - Input non-nil: the tool runs with this input instead of the model's.
//   - Deny non-nil: the tool does NOT run. The Deny payload becomes the
//     synthetic tool_result the model sees.
//   - AllowHosts non-empty: hostnames the hook approves for THIS tool
//     call (per-call scope, no server-side cache, not inherited by
//     sub-agents). Only takes effect when the hook's owner is listed
//     in the operator yaml's hooks.permit_host_widen.owners. Un-permitted
//     entries are dropped at the dispatcher with a WARN log + metric.
//     Matching semantics for each entry: a literal hostname (no
//     leading dot) is EXACT-match only ("acme.com" does not match
//     "careers.acme.com"); a leading-dot entry (".acme.com") is
//     suffix-match like the operator allowlist (matches "acme.com"
//     AND any subdomain). This is intentionally stricter than the
//     operator-list default so cautious hook authors can be surgical.
//
// Precedence: if Deny is set, AllowHosts is DROPPED (deny wins; we do
// not let a denied hook contribute hostnames to peers in the chain).
// If both Input and AllowHosts are set, both apply — the rewritten
// input executes against the widened policy.
//
// SECURITY — confused-deputy hazard: AllowHosts MUST NOT be derived
// blindly from PreHookCall.ToolCall.Input. The URL the model wants to
// fetch is untrusted. Hook authors must validate independently — e.g.,
// against the user's own preferences, a per-tenant allowlist, or a
// domain-reputation service. The audit event (host_widened) and the
// hooks_host_widen_total metric exist so operators can detect
// confused-deputy patterns post-hoc.
//
// If no field is set (or response body is empty / 204), the call
// passes through unchanged.
type PreHookResult struct {
	Input      json.RawMessage `json:"input,omitempty"`
	Deny       *ToolResult     `json:"deny,omitempty"`
	AllowHosts []string        `json:"allow_hosts,omitempty"`
}

// PostHookCall is the JSON payload sent to a Post webhook.
type PostHookCall struct {
	Phase    Phase  `json:"phase"`
	Owner    string `json:"owner"`
	HookName string `json:"hook_name"`
	// DeliveryID identifies this delivery of a signed hook (a HookDef with a
	// signing_secret); absent on an unsigned call. It is inside the signed
	// body, so a receiver dedupes on it — never on the X-Loomcycle-Delivery
	// header, which is an unsigned copy a replayer can change.
	DeliveryID string `json:"delivery_id,omitempty"`
	Agent      string `json:"agent"`
	UserID     string `json:"user_id,omitempty"`
	AgentID    string `json:"agent_id,omitempty"`
	RunContext
	ToolCall   ToolCall   `json:"tool_call"`
	ToolResult ToolResult `json:"tool_result"`
}

// PostHookResult is the response a Post (or PostFailure) webhook returns.
// Both fields may be set:
//   - Result non-nil replaces the result the model sees.
//   - AdditionalContext is appended to the result's text — INTO the
//     tool_result rather than as a separate block, so tool results still lead
//     the next user turn and the context survives a transcript replay.
//
// Empty response / 204 = pass through unchanged.
type PostHookResult struct {
	Result            *ToolResult `json:"result,omitempty"`
	AdditionalContext string      `json:"additional_context,omitempty"`
}

// LifecycleHookCall is the payload an agent_start or agent_stop hook
// receives. Like the tool payloads it carries no prompt or history; an
// agent_stop hook gets the answer it is deciding on.
type LifecycleHookCall struct {
	Phase    Phase  `json:"phase"`
	Owner    string `json:"owner"`
	HookName string `json:"hook_name"`
	// DeliveryID identifies this delivery of a signed hook (a HookDef with a
	// signing_secret); absent on an unsigned call. It is inside the signed
	// body, so a receiver dedupes on it — never on the X-Loomcycle-Delivery
	// header, which is an unsigned copy a replayer can change.
	DeliveryID string `json:"delivery_id,omitempty"`
	Agent      string `json:"agent"`
	UserID     string `json:"user_id,omitempty"`
	AgentID    string `json:"agent_id,omitempty"`
	RunContext
	// FinalText and StopReason are the answer an agent_stop hook decides on.
	FinalText  string `json:"final_text,omitempty"`
	StopReason string `json:"stop_reason,omitempty"`
	// StopHookActive is true when this answer is a retry after an agent_stop
	// hook blocked the previous one, and StopBlocks counts those blocks in a
	// row. A validator that would block forever can see it has already asked.
	StopHookActive bool `json:"stop_hook_active,omitempty"`
	StopBlocks     int  `json:"stop_blocks,omitempty"`
	// Subagent is the child's agent name (subagent_start / subagent_stop);
	// SubagentRunID its run, once it has one.
	Subagent      string `json:"subagent,omitempty"`
	SubagentRunID string `json:"subagent_run_id,omitempty"`
	// Status and Error say how a child (subagent_stop) or the run (run_end)
	// ended: completed, failed, cancelled or rejected.
	Status string `json:"status,omitempty"`
	Error  string `json:"error,omitempty"`
	// Trigger is what asked for a compaction (manual, auto, self);
	// ContextTokens and Window its footprint (pre_compact); BeforeTokens and
	// AfterTokens what it did (post_compact).
	Trigger       string `json:"trigger,omitempty"`
	ContextTokens int    `json:"context_tokens,omitempty"`
	Window        int    `json:"window,omitempty"`
	BeforeTokens  int    `json:"before_tokens,omitempty"`
	AfterTokens   int    `json:"after_tokens,omitempty"`
	// Walk says which team walk a run_end is about; absent on every other run.
	Walk *WalkInfo `json:"walk,omitempty"`
}

// WalkInfo is what a walk's run_end adds to a run's: what the receiver needs
// to find its own record of the work without reading the run back.
type WalkInfo struct {
	Team  string `json:"team"`
	DefID string `json:"def_id,omitempty"`
	// Started is false for a walk that ended before any of its states ran.
	Started bool `json:"started"`
	// Terminal is the end state reached; only a completed walk has one.
	Terminal string `json:"terminal,omitempty"`
	// BoardChunkID and BoardScope name the chunk the walk was bound to.
	BoardChunkID string            `json:"board_chunk_id,omitempty"`
	BoardScope   string            `json:"board_scope,omitempty"`
	Labels       map[string]string `json:"labels,omitempty"`
}

// LifecycleHookResult is what an agent_start or agent_stop hook returns.
// Empty response / 204 = allow.
//   - agent_start: decision "deny" (with a reason) stops the run before any
//     model call; additional_context is added to the prompt.
//   - agent_stop: decision "block" sends the reason back to the model as a
//     user turn and it answers again; "hold" holds the answer for a person's
//     verdict, as a run under review is held.
type LifecycleHookResult struct {
	Decision          string `json:"decision,omitempty"`
	Reason            string `json:"reason,omitempty"`
	AdditionalContext string `json:"additional_context,omitempty"`
}

// check refuses a result that does not apply to the phase, so a mistake in a
// hook is reported rather than read as "allow".
func (r LifecycleHookResult) check(p Phase) error {
	switch p {
	case PhaseAgentStart, PhaseSubagentStart, PhaseSubagentStop, PhasePreCompact:
		if p == PhasePreCompact && r.AdditionalContext != "" {
			return fmt.Errorf("additional_context does not apply to pre_compact; a compaction has no turn to add it to")
		}
		switch r.Decision {
		case "", "allow":
		case "deny":
			if r.AdditionalContext != "" {
				return fmt.Errorf("additional_context has nothing to go into when %s is denied", p)
			}
		default:
			return fmt.Errorf("decision %q does not apply to %s; it is \"allow\" or \"deny\"", r.Decision, p)
		}
	case PhaseAgentStop:
		if r.AdditionalContext != "" {
			return fmt.Errorf("additional_context does not apply to agent_stop; a block's reason is what the model is told")
		}
		switch r.Decision {
		case "", "allow", "hold":
		case "block":
			if strings.TrimSpace(r.Reason) == "" {
				return fmt.Errorf("a block needs a reason: it is what the model is told to fix")
			}
		default:
			return fmt.Errorf("decision %q does not apply to agent_stop; it is \"allow\", \"block\" or \"hold\"", r.Decision)
		}
	}
	return nil
}

// ToolCall is the wire shape for a tool invocation in hook payloads.
// Mirrors providers.ToolUse but stays in this package to avoid a
// circular import.
type ToolCall struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// ToolResult is the wire shape for a tool result in hook payloads.
// Mirrors tools.Result but stays in this package for the same reason.
type ToolResult struct {
	Text    string `json:"text"`
	IsError bool   `json:"is_error,omitempty"`
	// Error is the failure's structured classification, when the tool gave
	// one. Carried TO a hook so it can branch on the category rather than
	// parse the text; a hook's own returned result does not set it (the
	// runtime keeps the tool's).
	Error *ToolError `json:"error,omitempty"`
}

// ToolError is the wire shape of a classified tool failure (mirrors
// tools.ErrorInfo).
type ToolError struct {
	Category    string `json:"category"`
	Retryable   bool   `json:"retryable"`
	Description string `json:"description,omitempty"`
}

// Decision is one thing a hook did to a tool call, reported so the run can
// record it. A hook that passed the call through unchanged reports nothing.
type Decision struct {
	Owner string
	Name  string
	Phase Phase
	// Kind: "deny" | "rewrite_input" | "rewrite_output" | "context" |
	// "block" | "hold" | "unavailable" (the hook failed; FailMode says what
	// that meant), and a channel hook's "release" | "rewrite_body" | "drop".
	Kind     string
	FailMode FailMode
	// Reason is shown to the run's viewer and persisted: for "unavailable" it
	// is decisionReason's short category, never a webhook's URL or response.
	Reason            string
	UpdatedInput      json.RawMessage
	AdditionalContext string
}

// ErrNotRun: the server did not run the hook's body, since too many bodies run
// already. Whoever makes the others run on can cause it, and may be the one the
// hook is there to stop, so it counts as a failure of a closed hook whatever the
// hook's own fail mode.
var ErrNotRun = errors.New("the hook was not run")

// FailModeFor is the fail mode that applies to err, an error of h.
func FailModeFor(h *Hook, err error) FailMode {
	if errors.Is(err, ErrNotRun) {
		return FailClosed
	}
	return failModeOf(h)
}

// CodeRunner runs a code-js hook body. It lives outside this package so the
// dispatcher does not depend on the JavaScript engine; the server installs one
// only when code hooks are enabled.
type CodeRunner interface {
	// Compile parses a code body without running it, so a broken body is
	// refused at registration rather than at its first matching call.
	Compile(ctx context.Context, src string) error
	// Run executes the hook for one call. event names what is being decided
	// ("pre_tool_use", "post_tool_use", "post_tool_use_failure"); payload is
	// the same call a webhook would receive. It returns the hook's decision,
	// or an error that the dispatcher treats like an unreachable webhook.
	Run(ctx context.Context, h *Hook, event string, payload any) (CodeDecision, error)
}

// CodeDecision is what a code-js hook returns. A pre hook may deny, rewrite
// the input or grant hosts; a post hook may replace the output or add
// context. A field that does not apply to the hook's phase is refused, so a
// mistake in a hook body is reported rather than silently ignored.
type CodeDecision struct {
	// Decision is "allow" (or empty) to let the call through, "deny" to stop
	// it (pre and agent_start), "block" or "hold" (agent_stop).
	Decision          string          `json:"decision,omitempty"`
	Reason            string          `json:"reason,omitempty"`
	UpdatedInput      json.RawMessage `json:"updated_input,omitempty"`
	UpdatedOutput     *ToolResult     `json:"updated_output,omitempty"`
	AdditionalContext string          `json:"additional_context,omitempty"`
	AllowHosts        []string        `json:"allow_hosts,omitempty"`
	// UpdatedBody replaces a channel message's body (channel_publish only).
	UpdatedBody json.RawMessage `json:"updated_body,omitempty"`
}

// errUpdatedBodyChannelOnly refuses a channel hook's field in any other hook.
var errUpdatedBodyChannelOnly = fmt.Errorf("updated_body applies to channel_publish hooks only")

// preResult translates a pre hook's decision into the webhook response shape
// the pre chain already applies.
func (d CodeDecision) preResult(h *Hook) (PreHookResult, error) {
	if d.UpdatedOutput != nil || d.AdditionalContext != "" {
		return PreHookResult{}, fmt.Errorf("updated_output and additional_context apply to post hooks only")
	}
	if len(d.UpdatedBody) > 0 {
		return PreHookResult{}, errUpdatedBodyChannelOnly
	}
	switch d.Decision {
	case "", "allow":
		return PreHookResult{Input: d.UpdatedInput, AllowHosts: d.AllowHosts}, nil
	case "deny":
		text := d.Reason
		if text == "" {
			text = "tool_call denied by hook " + h.Owner + "/" + h.Name
		}
		return PreHookResult{Deny: &ToolResult{IsError: true, Text: text}}, nil
	default:
		return PreHookResult{}, fmt.Errorf("decision %q is not one of \"allow\", \"deny\"", d.Decision)
	}
}

// postResult translates a post / post_failure hook's decision.
func (d CodeDecision) postResult() (PostHookResult, error) {
	if len(d.UpdatedInput) > 0 || len(d.AllowHosts) > 0 {
		return PostHookResult{}, fmt.Errorf("updated_input and allow_hosts apply to pre hooks only")
	}
	if len(d.UpdatedBody) > 0 {
		return PostHookResult{}, errUpdatedBodyChannelOnly
	}
	if d.Decision != "" && d.Decision != "allow" {
		return PostHookResult{}, fmt.Errorf("decision %q does not apply after the tool ran; return updated_output to change its result", d.Decision)
	}
	return PostHookResult{Result: d.UpdatedOutput, AdditionalContext: d.AdditionalContext}, nil
}

// lifecycleResult translates an agent_start / agent_stop hook's decision.
func (d CodeDecision) lifecycleResult() (LifecycleHookResult, error) {
	if len(d.UpdatedInput) > 0 || d.UpdatedOutput != nil || len(d.AllowHosts) > 0 {
		return LifecycleHookResult{}, fmt.Errorf("updated_input, updated_output and allow_hosts apply to tool hooks only")
	}
	if len(d.UpdatedBody) > 0 {
		return LifecycleHookResult{}, errUpdatedBodyChannelOnly
	}
	return LifecycleHookResult{Decision: d.Decision, Reason: d.Reason, AdditionalContext: d.AdditionalContext}, nil
}

// channelResult translates a channel_publish hook's decision.
func (d CodeDecision) channelResult() (ChannelHookResult, error) {
	if len(d.UpdatedInput) > 0 || d.UpdatedOutput != nil || len(d.AllowHosts) > 0 || d.AdditionalContext != "" {
		return ChannelHookResult{}, fmt.Errorf("updated_input, updated_output, allow_hosts and additional_context apply to hooks on a run; a channel hook returns decision, updated_body and reason")
	}
	return ChannelHookResult{Decision: d.Decision, UpdatedBody: d.UpdatedBody, Reason: d.Reason}, nil
}

// eventFor names the thing a hook in this phase decides on, as a code body
// sees it. Only the tool phases are renamed; every other phase is its own name,
// so a phase added later is not silently presented to a body as a tool call.
func eventFor(p Phase) string {
	switch p {
	case PhasePre:
		return "pre_tool_use"
	case PhasePost:
		return "post_tool_use"
	case PhasePostFailure:
		return "post_tool_use_failure"
	default:
		return string(p)
	}
}
