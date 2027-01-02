package mcp

import (
	"encoding/json"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
	loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

// spawnPerRunProps is the JSON-schema fragment for every per-run knob the
// shared spawn shape (connector.SpawnRunRequest) accepts. It is spliced into
// BOTH spawn_run and spawn_runs.
//
// It is one declaration because it used to be two. The batch tool advertised
// none of these while accepting all of them — both handlers unmarshal the same
// struct, so a caller who already knew the names got them honoured and an agent
// reading the schema had no way to learn they existed. For a model-facing tool
// that is indistinguishable from not having the feature.
//
// Flat indentation is deliberate: it is spliced in at two different nesting
// depths and cannot align with both. Carries no leading or trailing comma.
const spawnPerRunProps = `
	"idempotency_key": {"type": "string", "description": "Makes starting this run safe to retry. A second call with the same key, from the same tenant and user, starts nothing: it is answered with the run the first call started, marked deduplicated, and waits for that run where it would have waited for its own. 1 to 200 characters of letters, digits and : . _ -. Fresh runs only (not with session_id). The request is not compared: the same key with a different prompt still returns the first run, so put what makes the work distinct into the key."},
	"max_wall_seconds": {"type": "integer", "minimum": 0, "description": "Bound how long this run may LIVE, in seconds (0 or absent = no bound; at most 30 days). Past it the run is cancelled, with everything it started, and ends cancelled with stop_reason wall_limit. Waits count; time the runtime is paused does not. It belongs to the run, not to this call, so it is the time bound to give a detached run, where timeout_ms is refused."},
	"admission": {"type": "string", "enum": ["wait", "reject"], "description": "What happens when the run cannot start at once because its user or its tenant already has its cap of runs active or every run slot is taken. \"wait\" (the default) accepts it as a queued run that starts when a slot frees; a waiting run does not time out, and get_run reports its place while it waits. The queue is bounded, though: one user may have only so many runs waiting (the operator's max_queued_runs_per_user, 16 by default) and the whole runtime only so many (max_queue_depth). A run past either bound is refused even under \"wait\", and the refusal carries queue_capacity (the bound) and queued_now (the runs holding it) — in spawn_runs, in that child's own slot — so send at most that many waiting runs at once and re-send only the refused children. \"reject\" refuses it at once instead (per_user_quota_exhausted, per_tenant_quota_exhausted or backpressure), for a caller that would rather retry elsewhere."},
	"retention": {"type": "string", "enum": ["none", "default"], "description": "\"none\" makes this a no-trace run: what it says is returned to you and stored nowhere — its events are kept as markers, its result and error as a class. It cannot then be continued, compacted or retuned, and it cannot be interactive. Omit (or \"default\") to leave the mode to the agent and your token, either of which may still make the run no-trace."},
	"metadata": {"type": "object", "description": "Non-secret structured metadata handed to the run (repo name, review policy, and the like). A code-js agent reads it as input.metadata; an LLM agent receives it as a trusted prompt block. NOT a place for credentials — those are user_credentials."},
	"sampling": {"type": "object", "description": "Optional per-run LLM sampling override, merged per-field over the agent's own block (unset fields inherit; omit to inherit entirely). temperature 0 is deterministic, which is not the same as unset. Each provider maps only what it supports.", "properties": {"temperature": {"type": "number", "minimum": 0, "maximum": 2}, "top_p": {"type": "number", "minimum": 0, "maximum": 1}, "top_k": {"type": "integer", "minimum": 1}, "frequency_penalty": {"type": "number", "minimum": -2, "maximum": 2}, "presence_penalty": {"type": "number", "minimum": -2, "maximum": 2}, "seed": {"type": "integer"}, "stop": {"type": "array", "items": {"type": "string"}}}},
	"tool_choice": {"type": "object", "description": "Optional per-run tool choice: whether and which tool the model must call, and for how many calls. Replaces the agent's own choice whole. until defaults to first_call; always is refused with required or tool, because the model could then never give a final answer. A model that cannot enforce it still runs, and the run reports what was not enforced.", "properties": {"mode": {"type": "string", "enum": ["auto", "none", "required", "tool"]}, "name": {"type": "string", "description": "The tool to call; only with mode tool."}, "until": {"type": "string", "enum": ["first_call", "until_called", "always"]}}, "required": ["mode"]},
	"output_format": {"type": "object", "description": "Optional per-run answer schema: the run's final answer is held to this JSON Schema (root type object) where the model supports it, and returned parsed as result.structured. Replaces the agent's own whole. A model that cannot enforce it still runs, and the run reports it.", "properties": {"type": {"type": "string", "enum": ["json_schema"], "description": "The only kind, and the default."}, "name": {"type": "string", "description": "Schema label, letters/digits/_/- up to 64 (default output)."}, "schema": {"type": "object", "description": "The JSON Schema; root type object."}}, "required": ["schema"]},
	"routing": {"type": "object", "description": "Optional per-run routing policy: how the agent's tier candidates are walked when this run starts. Replaces the agent's own block whole; {} turns queue-aware routing off for this run. It chooses only among the candidates the agent's definition declares. queue_aware is refused for an agent or a run pinned to a provider or model, which has only one place to go.", "properties": {"queue_aware": {"type": "boolean", "description": "Pass over a candidate whose provider is busy enough that the run's first call would wait longer than switch_after_ms, for the next available one."}, "switch_after_ms": {"type": "integer", "minimum": 0, "description": "The estimated wait, in milliseconds, that passes a candidate over (0 or absent = 20000)."}}},
	"compaction":       {"type": "object", "description": "Optional per-run context-compaction override, merged per-field over the agent's own block. Trigger compaction mid-run with the compact_run tool.", "properties": {"enabled": {"type": "boolean", "description": "Turn AUTO-compaction on for this run."}, "target_percentage": {"type": "integer", "minimum": 10, "maximum": 50, "description": "Summary aims for ~N% of the compacted span (default 10)."}, "keep_last_n": {"type": "integer", "minimum": 0, "description": "Keep the last N messages verbatim (default 4; 0 = summarize all)."}, "keep_first": {"type": "boolean", "description": "Pin the first user message (the task) verbatim (default true)."}, "autocompact_at_pct": {"type": "integer", "minimum": 50, "maximum": 95, "description": "Auto-compact when used/window ≥ N% (default 80; only when enabled + the provider reports a window)."}, "model": {"type": "string", "description": "Optional cheaper/faster summary model served by the same provider."}}},
	"context":          {"type": "object", "description": "Optional per-run layered-context / retention override, merged per-field over the agent's own context block.", "properties": {"mode": {"type": "string", "enum": ["append", "recap", "stateful", "auto"], "description": "Retention strategy: append (default) | recap (L1 reasoning-recap) | stateful (L2 structured state) | auto (tier-routed: local to recap, frontier to stateful)."}, "keep_last_n": {"type": "integer", "minimum": 0, "description": "Recent tool_use/tool_result pairs kept verbatim in recap mode (default 6)."}, "reasoning": {"type": "string", "enum": ["recap", "drop", "keep"], "description": "R-layer policy in recap mode (default recap)."}, "recap_max_chars": {"type": "integer", "minimum": 0, "description": "Bound on the running recap note (default 512)."}, "model": {"type": "string", "description": "Run the recap call on a different model served by the SAME provider (default: the run's own model). For a cheap non-thinking summarizer beside a thinking chat model."}, "autorecap_at_pct": {"type": "integer", "minimum": 50, "maximum": 95, "description": "Recap when used/window over N pct (default 80)."}, "state_schema": {"type": "object", "description": "JSON-Schema (object with typed properties) each state patch is validated against, in stateful mode."}, "on_invalid_patch": {"type": "string", "enum": ["retry", "fail"], "description": "Stateful policy on an invalid patch (default retry)."}, "max_patch_retries": {"type": "integer", "minimum": 0, "description": "Bounded rollback-retry on an invalid patch (default 2)."}, "recall": {"type": "boolean", "description": "Embed each evicted span so a later Recall can fetch back what distillation dropped."}, "harvest_to_memory": {"type": "boolean", "description": "Bank each evicted span to persistent memory for the consolidator."}, "evict": {"type": "object", "description": "Let the agent take tool results out of its own context (Context op=context_items and op=evict); giving the block, even empty, is the grant.", "properties": {"apply": {"type": "string", "enum": ["deferred", "now"], "description": "When an eviction replaces the text: deferred waits for a moment that does not waste the prompt cache, now replaces it before the next model call. Omit for the serving provider's default."}, "tool_results": {"type": "object", "description": "Turn on automatic eviction of old, large tool results; giving the block, even empty, turns it on.", "properties": {"older_than_calls": {"type": "integer", "minimum": 1, "description": "A result can be evicted once this many model calls were made since it arrived (default 10)."}, "min_chars": {"type": "integer", "minimum": 0, "description": "Leave a result with fewer characters alone (default 2000)."}, "keep_last": {"type": "integer", "minimum": 0, "description": "Never evict this many of the newest results (default 3)."}, "exclude_tools": {"type": "array", "items": {"type": "string"}, "description": "Tools whose results are never evicted automatically: Tool, or Tool.op for one operation."}}}, "duplicates": {"type": "boolean", "description": "Keep one copy when a repeated call returns the same text (default true)."}, "duplicates_changed": {"type": "boolean", "description": "When a repeated call that only reads returns different text, evict the earlier result (default false)."}, "duplicates_tools": {"type": "array", "items": {"type": "string"}, "description": "Correct which calls duplicates_changed takes to be reads: Tool or Tool.op adds one, a leading - removes one."}}}}},
	"max_context_tokens": {"type": "integer", "minimum": 1, "description": "Optional per-run context-WINDOW override in tokens (wins over the agent's own max_context_tokens; omit to inherit it, which itself defers to the provider/driver default). Distinct from a model's output cap; primarily for local inference (Ollama num_ctx)."},
	"prompt_cache": {"type": "object", "description": "Optional per-run prompt-cache choice, merged per-field over the agent's own prompt_cache block (unset fields inherit; omit to inherit entirely). It changes what the run costs, never what the model answers, and the children this run starts inherit it. Any other value is refused.", "properties": {"conversation": {"type": "string", "enum": ["auto", "off"], "description": "auto (the default) caches the conversation so each call reads earlier turns from cache; off caches the system prompt alone."}, "ttl": {"type": "string", "enum": ["5m", "1h"], "description": "How long Anthropic keeps what a call writes: 5m (the default) or 1h. A 1h write costs more; it pays off when turns come more than 5 minutes apart."}}},
	"model": {"type": "string", "description": "Run this child on a specific model. Must be one the agent's definition already allows; naming a model pins it, so the tier stops choosing."},
	"provider": {"type": "string", "description": "Run this child on a specific provider. Must be one its definition already allows; this narrows the tier's cascade to that vendor rather than replacing it."},
	"tier": {"type": "string", "description": "Route this child through a different configured tier."},
	"effort": {"type": "string", "enum": ["low", "medium", "high"], "description": "Reasoning-effort hint for this child. Any other value is refused rather than ignored."},
	"max_tokens": {"type": "integer", "minimum": 1, "description": "Per-reply output cap for this child. May be raised above its definition's."},
	"max_iterations": {"type": "integer", "minimum": 1, "description": "Loop bound for this child. May be raised above its definition's."},
	"unbounded_iterations": {"type": "boolean", "description": "Lift or restore this child's loop bound. false bounds an otherwise-unbounded agent for this run only."},
	"max_concurrent_children": {"type": "integer", "minimum": 1, "description": "How wide this child may itself fan out. May only be LOWERED below what its definition allows; raising it is refused, because this is the only bound on fan-out there is."},
	"retry_attempts": {"type": "integer", "minimum": 0, "description": "How many times to retry the same provider before falling back. 0 disables retrying for this child."},
	"memory_inject_max_tokens": {"type": "integer", "minimum": 0, "description": "Token budget for memory injected into this child's prompt. 0 injects none."},
	"memory_index_max_bytes": {"type": "integer", "minimum": 0, "description": "Byte budget for this child's memory index. 0 omits it."},
	"inject_tool_guide": {"type": "boolean", "description": "Whether to inject the generated tool guide into this child's prompt."},
	"interactive": {"type": "boolean", "description": "Park this child at its turn boundaries instead of finishing, so an operator can steer it. Also settable on a run that is ALREADY GOING \u2014 that is the point, since nobody knows at start that they will need to correct it. false releases a run that was started interactive."},
	"wake_on_child_end": {"type": "boolean", "description": "With interactive: while the run is parked for its operator, a background child it started with notify that ends starts a turn of its own, with the children note (marked wake) as its first event. Bounded with channel wakes: at most 100 such turns between two operator turns, and not over a hard token budget. Also settable on a run that is already going; it applies from the run's next park. Ignored on a run that is not interactive."},
	"review": {"type": "boolean", "description": "Hold this child's finished answer for an operator's verdict instead of completing. The call returns once the answer is approved, or when the run is rejected. Also settable on a run that is already going; false releases a held run as approved."},
	"review_ttl_seconds": {"type": "integer", "minimum": 0, "description": "With review: end a held answer that gets no verdict within this many seconds as rejected. Each hold gets the full window. Omit or 0 for no deadline — a hold then waits for a person."},
	"hooks": {"type": "object", "description": "Hooks this child adds to its agent's own, by event (pre, post, post_failure, agent_start, agent_stop, subagent_start, subagent_stop, pre_compact, post_compact, run_end). Each event takes a list of entries: a hook definition name (\"gate\", or \"gate@3\" pinned) or an inline webhook {name, url, fail_mode, timeout_ms, headers}. Only ever added — nothing here removes a hook the agent carries — and sub-agents it starts inherit them. They cannot widen the hosts the agent may reach.", "additionalProperties": {"type": "array"}},
	"tool_hooks": {"type": "object", "description": "Hooks for one tool of this child's agent, by tool name: {\"WebFetch\": {\"pre\": [...], \"post\": [...], \"post_failure\": [...]}}. The tool must be one the agent has. Same entries and rules as hooks.", "additionalProperties": {"type": "object"}},
	"interruption": {"type": "object", "description": "Narrow whether this child may ASK a human a question: enabled must be true to keep asking, kinds keeps only those its definition also allows, max_pending takes the smaller. It never grants the Interruption tool to an agent that does not already hold it.", "properties": {"enabled": {"type": "boolean"}, "kinds": {"type": "array", "items": {"type": "string"}}, "max_pending": {"type": "integer", "minimum": 0}}},
	"history_preload": {"type": "string", "enum": ["off"], "description": "\"off\" starts this new session without the agent's history_preload: no block of the user's recent chats with the agent at its first turn. The only value — a run can switch the preload off, never on. Ignored on a continuation, which is never preloaded."}`

// retuneProps is the JSON-schema fragment for a RETUNE, which accepts a
// strictly smaller set than a spawn: the twelve per-run overrides plus
// interactive, interruption, review, tool_choice and output_format, and NOT
// sampling / compaction / context / max_context_tokens / metadata.
//
// Spliced from spawnPerRunProps' own entries rather than rewritten, so the two
// tools cannot end up describing the same field differently — but filtered,
// because advertising a field the endpoint ignores is the same defect as hiding
// one that works, pointed the other way.
var retuneProps = filterProps(spawnPerRunProps, []string{
	"model", "provider", "tier", "effort",
	"max_tokens", "max_iterations", "unbounded_iterations", "max_concurrent_children",
	"retry_attempts", "memory_inject_max_tokens", "memory_index_max_bytes",
	"inject_tool_guide", "interactive", "interruption", "review",
	"tool_choice", "output_format", "routing", "wake_on_child_end",
}) + `,
	"interactive_ttl_seconds": {"type": "integer", "minimum": 0, "description": "Only for a member of a team walk, with interactive: end a park that gets no message within this many seconds. The member finishes on its last answer and the walk goes on. Applies from the member's next park; 0 removes it."}`

// filterProps keeps the named entries of a schema-property fragment, in the
// fragment's own order. Each entry is one line, which is what makes this safe;
// TestRetuneSchema_MatchesWhatTheEndpointAccepts fails if that stops being true.
func filterProps(fragment string, keep []string) string {
	want := make(map[string]bool, len(keep))
	for _, k := range keep {
		want[k] = true
	}
	var out []string
	for _, line := range strings.Split(fragment, "\n") {
		t := strings.TrimSpace(line)
		if !strings.HasPrefix(t, `"`) {
			continue
		}
		name := strings.SplitN(strings.TrimPrefix(t, `"`), `"`, 2)[0]
		if want[name] {
			out = append(out, "\t"+strings.TrimSuffix(t, ","))
		}
	}
	return strings.Join(out, ",\n")
}

// toolDescriptors returns the MCP tool catalogue. Count is asserted
// by TestServer_ToolsList in server_test.go — let that test be the
// authoritative source of "how many tools" rather than restating it
// here (the comment would otherwise drift on every new addition).
// Each descriptor carries name + description + input schema. Builtin
// wrappers source their schema from the underlying tool via
// builtinSchema(), so the advertised inputSchema is the tool's real
// discriminated-op schema and can't drift from it; the remaining
// connector-backed descriptors carry hand-written schemas validated at
// the connector layer.
//
// Naming convention: flat `verb_noun` for actions; single-word for
// builtin wrappers (memory, channel, agentdef, skilldef, evaluation, context)
// whose inner `op` field already discriminates the operation.
func toolDescriptors() []loommcp.ToolDescriptor {
	return append(append(baseToolDescriptors(), aclToolDescriptors()...), clientDefToolDescriptor(), egressRouteDefToolDescriptor(), outboundWebhookDefToolDescriptor(), designSystemDefToolDescriptor(), fontDefToolDescriptor(), telemetryToolDescriptor(), modelConfigToolDescriptor(), calcToolDescriptor(), workspaceToolDescriptor(), streamWalksToolDescriptor(), listWalkStepsToolDescriptor(), walkGroupToolDescriptor())
}

// reviewRunSchema is review_run's input.
const reviewRunSchema = `{
	"type": "object",
	"required": ["agent_id", "decision"],
	"properties": {
		"agent_id": {"type": "string", "description": "The handle spawn_run returned."},
		"decision": {"type": "string", "enum": ["approve", "reject"]},
		"feedback": {"type": "string", "description": "reject only: what to change. Omit to end the run rejected."},
		"round": {"type": "integer", "minimum": 1, "description": "The round of the answer you read (get_run's held_review.round). The verdict is refused if the run has been revised since. Omit to rule on whatever is held."}
	}
}`

func baseToolDescriptors() []loommcp.ToolDescriptor {
	return []loommcp.ToolDescriptor{
		// --- Run lifecycle ---
		{
			Name:        "spawn_run",
			Description: "Run ONE agent to completion and return its final text plus token usage. BLOCKS for the whole run. Supply exactly one of `agent` (a fresh run against a registered agent) or `session_id` (continue an existing session); supplying both, or neither, is refused. Optional per-run overrides \u2014 `sampling`, `compaction`, `context` and the routing/budget knobs (`model`, `provider`, `tier`, `effort`, the max_* caps) \u2014 apply to this run only and select WITHIN what the agent's definition already allows; they cannot widen it. When the session opted in via initialize.capabilities.loomcycle.runEvents=true, intermediate events arrive as notifications/loomcycle/run_event while the call is open. Do NOT call it N times in parallel to fan out \u2014 one MCP connection serializes them, so they run one after another; spawn_runs does N concurrently server-side. Do NOT use it to resume a PARKED run awaiting input \u2014 that is a session continuation via `session_id`, not a fresh `agent`. A long run holds the connection for its duration; there is no detached form of this tool.",
			InputSchema: rawJSON(`{
				"type": "object",
				"properties": {
					"agent":            {"type": "string", "description": "Registered agent name. Required for fresh runs; ignored for continuations (session's stored agent is authoritative)."},
					"segments":         {"type": "array",  "description": "Prompt segments — each {role, content:[blocks]}. Typically required for fresh runs; continuations may omit when the caller has nothing new to add.", "items": {"type": "object", "required": ["role", "content"], "properties": {"role": {"type": "string", "enum": ["system", "user"]}, "content": {"type": "array", "items": {"type": "object", "required": ["type"], "properties": {"type": {"type": "string", "enum": ["trusted-text", "untrusted-block", "image"]}, "text": {"type": "string"}, "cacheable": {"type": "boolean"}, "kind": {"type": "string", "description": "untrusted-block source label (e.g. web_content); code keeps the text exactly as written"}, "media_type": {"type": "string", "enum": ["image/png", "image/jpeg", "image/gif", "image/webp"], "description": "image blocks only; valid only in a user segment"}, "data": {"type": "string", "description": "image blocks only: base64-encoded image bytes, NO data: prefix"}}}}}}},
					"session_id":       {"type": "string", "description": "Set to continue an existing session. When set, agent is ignored."},
					"tenant_id":        {"type": "string"},
					"user_id":          {"type": "string"},
					"agent_id":         {"type": "string", "description": "Optional caller-supplied tracking handle."},
					"user_tier":        {"type": "string"},
					"user_bearer":      {"type": "string", "description": "Per-run MCP bearer (substituted into ${run.user_bearer} in mcp_servers.*.headers)."},
					"user_credentials": {"type": "object", "additionalProperties": {"type": "string"}, "description": "Per-tool named credentials map. Keys [a-zA-Z0-9_-]{1,64}; values arbitrary strings. Substituted into ${run.credentials.<name>} in mcp_servers.*.headers. Coexists with user_bearer (legacy promotes to user_credentials.default for back-compat)."},
					"tools":    {"type": "array", "items": {"type": "string"}},
					"allowed_hosts":    {"type": "array", "items": {"type": "string"}, "description": "OMIT for no narrowing (operator's static allowlist applies). Pass empty array [] to DENY ALL outbound HTTP. Pass non-empty array to intersect with operator's list."},
					"web_search_filter": {"type": "string", "enum": ["drop", "keep"]},
					"parent_context":   {"type": "object", "description": "v0.12.x opaque caller-tracking lineage carried verbatim, inherited by every sub-agent, and echoed on the per-agent report surfaces so a consumer can attribute a child sub-agent's usage to the user-initiated request.", "properties": {"root_agent_run_id": {"type": "string"}, "function_key": {"type": "string"}, "tier_at_run": {"type": "string"}}},
					"timeout_ms":       {"type": "integer", "minimum": 1, "description": "Optional transport timeout: max milliseconds this spawn_run call may block before loomcycle cancels the run and returns status:\"timeout\" instead of hanging. Narrows the operator default (LOOMCYCLE_MCP_SPAWN_RUN_TIMEOUT_MS) — it can shorten but not exceed it. Omit to block until the run finishes — a run has no time limit of its own unless you give it max_wall_seconds (or, for a code-js run, its run_timeout_seconds budget), so omitting both can block indefinitely. This is a transport bound on the call; max_wall_seconds is the bound on the run."},
					` + spawnPerRunProps + `
				},
				"anyOf": [
					{"required": ["agent"]},
					{"required": ["session_id"]}
				]
			}`),
		},
		{
			Name:        "spawn_runs",
			Description: "Run up to 32 agents CONCURRENTLY in one call and, by default, block until all of them settle, returning one index-aligned envelope \u2014 result[i] belongs to spawns[i]. Each child is a FRESH run; there is no session continuation here. Each child spec takes the same per-run overrides spawn_run does \u2014 sampling, compaction, context and the routing/budget knobs \u2014 so one batch can fan the same agent out across different models or budgets. Concurrency is server-side and still bounded by the per-user admission gate. A child that fails is reported in its own slot and never fails the batch, so always read per-child status rather than assuming success. USE THIS for any fan-out: N parallel spawn_run calls serialize over the single MCP connection and will be slower for no benefit. To start the runs and NOT wait for them, pass mode 'detach': the call returns as soon as every child has started or queued, each with status 'running' (or 'queued' while it waits for a run slot, starting by itself when one frees) and its run_id and agent_id, and the runs go on after the call returns \u2014 read each later with get_run by run_id, and stop one with cancel_run. A child that could not start is reported in its own slot either way. Do NOT use it to continue sessions. Over 32 spawns is refused rather than truncated.",
			InputSchema: rawJSON(`{
				"type": "object",
				"required": ["spawns"],
				"properties": {
					"spawns": {
						"type": "array",
						"minItems": 1,
						"maxItems": 32,
						"description": "The child runs to fan out (each a fresh run; session_id is ignored).",
						"items": {
							"type": "object",
							"required": ["agent"],
							"properties": {
								"agent":            {"type": "string", "description": "Registered agent name."},
								"segments":         {"type": "array", "description": "Prompt segments — each {role, content:[blocks]}.", "items": {"type": "object", "required": ["role", "content"], "properties": {"role": {"type": "string", "enum": ["system", "user"]}, "content": {"type": "array", "items": {"type": "object", "required": ["type"], "properties": {"type": {"type": "string", "enum": ["trusted-text", "untrusted-block", "image"]}, "text": {"type": "string"}, "cacheable": {"type": "boolean"}, "kind": {"type": "string", "description": "untrusted-block source label"}, "media_type": {"type": "string", "enum": ["image/png", "image/jpeg", "image/gif", "image/webp"], "description": "image blocks only"}, "data": {"type": "string", "description": "image blocks only: base64 image bytes, NO data: prefix"}}}}}}},
								"tenant_id":        {"type": "string"},
								"user_id":          {"type": "string"},
								"agent_id":         {"type": "string", "description": "Optional caller-supplied tracking handle."},
								"user_tier":        {"type": "string"},
								"user_bearer":      {"type": "string"},
								"user_credentials": {"type": "object", "additionalProperties": {"type": "string"}},
								"tools":    {"type": "array", "items": {"type": "string"}},
								"allowed_hosts":    {"type": "array", "items": {"type": "string"}, "description": "OMIT for no narrowing; [] denies all outbound HTTP; non-empty intersects the operator list."},
								"web_search_filter": {"type": "string", "enum": ["drop", "keep"]},
								"parent_context":   {"type": "object", "properties": {"root_agent_run_id": {"type": "string"}, "function_key": {"type": "string"}, "tier_at_run": {"type": "string"}}, "description": "Set a shared root_agent_run_id across the spawns to group the batch for cost attribution."},` + spawnPerRunProps + `
							}
						}
					},
					"mode":       {"type": "string", "enum": ["join", "detach"], "description": "\"join\" (default): block until all children settle and return their results. \"detach\": return each child's run_id once it has started or queued; the runs continue after the call and are read with get_run."},
					"timeout_ms": {"type": "integer", "minimum": 1, "description": "Optional join deadline: a child this call started that is still running when it elapses is cancelled and reported with a cancelled status in-envelope. Without it the server's default (an hour unless the operator set another) only stops the wait: a child still running then is NOT cancelled — it comes back with its current status (running, or queued) and its run_id, and goes on; read it later with get_run. A child whose idempotency_key named an existing run is never cancelled; it comes back with that run's current status. Either way a child cut off this way says in its error that the join timed out, and the other children are reported as usual. Refused with mode \"detach\", which does not wait."}
				}
			}`),
		},
		{
			Name:        "cancel_run",
			Description: "Stop ONE in-flight run by agent_id, cascading to every sub-agent it spawned. Idempotent \u2014 cancelling a finished or unknown run is not an error. Takes `agent_id`, the handle spawn_run returned. Use it to stop a run that is looping, expensive or no longer wanted. Do NOT use it to stop the whole deployment \u2014 that is pause_runtime, which quiesces new admissions without killing work in flight. Do NOT expect a partial result: cancellation ends the run, it does not return what it had so far; read the transcript separately if you need that. It does not undo side effects the run already committed.",
			InputSchema: rawJSON(`{
				"type": "object",
				"required": ["agent_id"],
				"properties": {
					"agent_id": {"type": "string"},
					"reason":   {"type": "string"}
				}
			}`),
		},
		{
			Name:        "get_run",
			Description: "Return the current status of ONE run. Pass exactly one of `run_id` or `agent_id` \u2014 both, or neither, is refused. `run_id` names one specific run; `agent_id` (the handle spawn_run returned) resolves to that agent's LATEST run, so when several runs share an agent id \u2014 every walk of a team is filed under `team:<name>` \u2014 read by run_id. Reports status, usage, lineage (parent_context, parent_run_id, and root_run_id: the run at the top of the spawn tree), for a running run what it is blocked on (awaited_state), for one held for review the answer it waits for a verdict on (held_review: round, answer), and for a queued run (accepted, waiting for a run slot) its place (queue_position, 1 = next) and why it waits (queue_reason: user_cap, tenant_cap or global_cap; walk_limit for a team walk that waits for its walk group). Use it to poll a run you hold a handle for. Do NOT use it to browse or search runs you have no handle for \u2014 that is list_runs, which is filtered by user. It returns a status snapshot, not the conversation: for the transcript, read the run's own surfaces.",
			InputSchema: rawJSON(`{
				"type": "object",
				"properties": {
					"run_id":   {"type": "string", "description": "One specific run. Exclusive with agent_id."},
					"agent_id": {"type": "string", "description": "The agent's latest run. Exclusive with run_id."}
				}
			}`),
		},
		{
			Name:        "compact_run",
			Description: "Summarize a run's conversation so it can continue with freed context. Targets a run by `agent_id` (resolved to its run_id). Returns {compacted, before_tokens, after_tokens, applied}, where applied is 'live' (pushed into the running loop), 'marker' (persisted for a terminal run's next continuation) or 'noop' (too short to be worth compacting). Honours the agent's own compaction settings \u2014 keep_last_n, keep_first, target_percentage and the summary model. A LIVE run must be PARKED, awaiting input: a mid-turn run is refused rather than compacted underneath itself, so park it first or wait. Do NOT reach for it to shorten output \u2014 it rewrites the run's own history, not what the run returns to you. 'noop' is a normal answer, not a failure.",
			InputSchema: rawJSON(`{
				"type": "object",
				"required": ["agent_id"],
				"properties": {
					"agent_id": {"type": "string"},
					"reason":   {"type": "string", "description": "Optional free-text note (audit only)."}
				}
			}`),
		},
		{
			Name:        "delete_run_tree",
			Description: "Permanently delete a run together with every run it spawned, and what is stored about them: their transcripts (events), their sessions when no other run is left in them, interrupts, evaluations of them, queued memory rows and indexed conversation turns. Pass exactly one of `run_id` (that run and all its descendants) or `session_id` (every run of that session, each with its descendants). Returns {deleted_runs, counts, kept, not_reached}: `counts` is rows removed per table, `kept` names what is left on purpose (the usage ledger: tokens and cost stay), and `not_reached` names where a copy may still be that this call cannot remove \u2014 stored snapshots, export files already written, facts memory consolidation derived from the sessions, and \u2014 for a run another run spawned \u2014 that parent's own transcript of the call and its result. A tree with a run that is still running, awaiting input or paused is refused whole and nothing is deleted: stop it with cancel_run first. A run that does not exist, was already deleted, or is not yours to read returns zero counts rather than an error, so repeating the call is safe. It needs the `runs:delete` scope, which a token has only if it was granted when the token was minted (an admin or a tenant operator always has it). This cannot be undone. Do NOT use it to stop a run \u2014 that is cancel_run. Do NOT use it to discard a run that was configured and never started \u2014 that is configured_run op=delete. Do NOT use it to remove everything about a person \u2014 that is erasure.",
			InputSchema: rawJSON(`{
				"type": "object",
				"properties": {
					"run_id":     {"type": "string", "description": "Delete this run and every run under it. Exclusive with session_id."},
					"session_id": {"type": "string", "description": "Delete every run of this session, each with the runs under it. Exclusive with run_id."}
				}
			}`),
		},
		{
			Name:        "configured_run",
			Description: "Create a run WITHOUT starting it, edit it, then start or discard it. op=create validates a run exactly as spawn_run would \u2014 same agent, segments and per-run overrides \u2014 but stores it instead of running it: it takes no concurrency slot and no token budget, and returns {run_id, agent_id, session_id, status:\"configured\", draft}. op=update replaces fields of the draft: pass `patch`, an object in the same field names, where null removes a field; the agent, the user, the agent_id and credentials cannot be changed. op=start runs the draft to completion and BLOCKS like spawn_run, returning the same result; admission happens here, so a busy or over-budget refusal leaves the run configured to start again later. op=delete discards the draft. Use it when a run should be reviewed or adjusted before it spends anything. Do NOT pass user_bearer or user_credentials to create \u2014 a configured run never stores them; give them to start. Do NOT use op=delete on a run that has started \u2014 cancel_run stops a live run.",
			InputSchema: rawJSON(`{
				"type": "object",
				"required": ["op"],
				"properties": {
					"op":               {"type": "string", "enum": ["create", "update", "start", "delete"]},
					"run_id":           {"type": "string", "description": "The configured run, from create. Required for update, start and delete."},
					"agent":            {"type": "string", "description": "create: the registered agent to run."},
					"segments":         {"type": "array", "description": "create: prompt segments, as for spawn_run.", "items": {"type": "object", "required": ["role", "content"], "properties": {"role": {"type": "string", "enum": ["system", "user"]}, "content": {"type": "array", "items": {"type": "object", "required": ["type"], "properties": {"type": {"type": "string", "enum": ["trusted-text", "untrusted-block", "image"]}, "text": {"type": "string"}, "cacheable": {"type": "boolean"}, "kind": {"type": "string", "description": "untrusted-block source label (e.g. web_content); code keeps the text exactly as written"}, "media_type": {"type": "string", "enum": ["image/png", "image/jpeg", "image/gif", "image/webp"], "description": "image blocks only; valid only in a user segment"}, "data": {"type": "string", "description": "image blocks only: base64-encoded image bytes, NO data: prefix"}}}}}}},
					"user_id":          {"type": "string"},
					"agent_id":         {"type": "string", "description": "create: optional caller-chosen handle; refused if a live or configured run already holds it."},
					"user_tier":        {"type": "string"},
					"tools":            {"type": "array", "items": {"type": "string"}},
					"allowed_hosts":    {"type": "array", "items": {"type": "string"}, "description": "OMIT for no narrowing. Empty array [] denies all outbound HTTP; a non-empty array intersects with the operator's list."},
					"web_search_filter": {"type": "string", "enum": ["drop", "keep"]},
					"run_timeout_seconds": {"type": "integer", "minimum": 1, "description": "create: a code-js run's time budget once started; time it spends waiting (on sub-agents, channels, answers) does not count. A model-driven run ignores it; max_wall_seconds bounds any run's lifetime."},
					"patch":            {"type": "object", "description": "update: the fields to replace, in the same names create takes; null removes one."},
					"user_bearer":      {"type": "string", "description": "start: per-run MCP bearer, as for spawn_run."},
					"user_credentials": {"type": "object", "additionalProperties": {"type": "string"}, "description": "start: per-tool named credentials, as for spawn_run."},
					` + spawnPerRunProps + `
				}
			}`),
		},
		{
			Name:        "review_run",
			Description: "Rule on a run that is HELD FOR REVIEW — one started or retuned with review:true whose answer is waiting for a verdict. Targets the run by `agent_id`. decision \"approve\" lets it complete on the answer it was held on. decision \"reject\" with `feedback` sends the feedback to the agent as its next message; it revises and is held again for another verdict. decision \"reject\" without feedback ends the run with status \"rejected\". Returns {run_id, decision, delivered}. Use it only as the reviewer of someone else's work: it decides whether an answer stands. Do NOT use it on a run that is still working or waiting for input — it is refused as not held; wait for the hold. Do NOT pass feedback with approve — it is refused, because nobody would read it. Do NOT use it to talk to a run that is not held — spawn_run with its session_id sends a message.",
			InputSchema: rawJSON(reviewRunSchema),
		},
		{
			Name:        "retune_run",
			Description: "Change a RUNNING agent's settings without sending it a turn. Targets a run by `agent_id`. Use it to take hold of a run that is going the wrong way: move it to a different model, raise its iteration bound, or park it at its next turn boundary so a person can correct it (`interactive`). `tool_choice` and `output_format` replace the run's own whole and take effect from its next turn; a replaced tool_choice counts `until` from there, and mode auto removes the forcing. Returns the run's merged configuration, which is what it now holds — not an echo of what you sent, because the merge is not a field-wise union: naming a model clears the provider, and naming a tier clears the model. Overrides select WITHIN what the agent's definition already allows and cannot widen it; one it forbids is REFUSED here rather than applied and discovered later. A member of a team walk parks too, and its walk waits: it goes on when you send `interactive` false, or when `interactive_ttl_seconds` passes with no message. It refuses `wake_on_child_end` and `review` set to true: its walk decides what is held. Do NOT use it to send the agent a message — that is spawn_run with the run's session_id, and a retune deliberately writes nothing to the transcript that the operator did not say. At least one field is required: an empty call is refused rather than reported as a no-op change.",
			InputSchema: rawJSON(`{
				"type": "object",
				"required": ["agent_id"],
				"properties": {
					"agent_id": {"type": "string", "description": "The handle spawn_run returned."},
					` + retuneProps + `
				}
			}`),
		},
		{
			Name:        "identity",
			Description: identityDescription(),
			InputSchema: identityMCPSchema(),
		},
		{
			Name: "erasure",
			Description: "Report or erase everything this deployment holds about one SUBJECT (a user id), " +
				"scoped to your own tenant. op=report (default) is read-only and returns three tiers: " +
				"tier1_covered (deletable with existing primitives), tier2_uncovered (subject-keyed but " +
				"nothing deletes it — credentials are the ones that matter), and tier3_residue (facts ABOUT " +
				"the subject living in scopes they do not own, found only by tracing provenance from their " +
				"chats). op=execute removes tiers 1 and 2. " +
				"Tier 2 includes the subject's group memberships and the access-control bindings to it " +
				"(acl_memberships, acl_bindings), and its member bearer tokens (operator_tokens), which " +
				"execute revokes at once together with the bindings to them (acl_token_bindings). The " +
				"`access` field names them: {groups, lists, tokens:[{def_id, name}]} — what a report or " +
				"dry run would remove, or what execute did; never a token value. A token holding an " +
				"operator scope is left and named under retained. Groups and bindings declared in the " +
				"config file are reported but cannot be erased — they must be removed from the config. " +
				"Tier 2 also counts the tenant's ontology subjects bound to the user (subject_bindings), named in bound_subjects as " +
				"{document_id, natural_key, path} (ones you may not read are only counted, in bound_subjects_withheld): execute clears " +
				"each binding, announces `erased` (not_announced says why not) and never deletes the subject (your call, with the document " +
				"tool); it also redacts their instance entries' copies in ontology releases (ontology_release_entries; see retained). " +
				"Tier 2 also counts the subject's account (account) and sign-in rows (sign_in_*: login identities, " +
				"password and second factors, passkeys, sessions, app sign-ins, device logins, invites and resets): " +
				"execute ends the app sign-ins and deletes those rows, and keeps the user record as a disabled " +
				"tombstone with no personal data, which no sign-in gate admits and which can never be re-enabled " +
				"or registered again. A principal declared in the config file with that subject still signs in " +
				"(an erasure cannot edit the config): it is named under retained.config_principal — remove it there. " +
				"IT DEFAULTS TO A DRY RUN: pass dry_run:false AND confirm equal to the subject to actually " +
				"delete, which is irreversible. " +
				"IMPORTANT: tier-3 residue is traceable only through the subject's chats, which execute " +
				"deletes — so a report run AFTERWARDS shows residue 0 while those facts remain. The execute " +
				"response is the only durable record of what was not reached; keep it. " +
				"The usage/cost ledger is retained by design (accounting records). " +
				"The tenant is taken from your credentials and cannot be passed.",
			InputSchema: rawJSON(`{
				"type": "object",
				"required": ["subject"],
				"properties": {
					"subject": {"type": "string", "description": "The user id whose footprint to report or erase."},
					"op":      {"type": "string", "enum": ["report", "execute"], "description": "report (default, read-only) or execute."},
					"dry_run": {"type": "boolean", "description": "execute only. Defaults TRUE — omitting it deletes nothing."},
					"confirm": {"type": "string", "description": "execute only. Must equal subject when dry_run is false."}
				}
			}`),
		},
		{
			Name:        "ontology",
			Description: ontologyToolDescription,
			InputSchema: rawJSON(ontologyToolSchema),
		},
		{
			Name:        "review",
			Description: reviewToolDescription,
			InputSchema: rawJSON(reviewToolSchema),
		},
		{
			Name: "retention_override",
			Description: "Store the runs of ONE no-trace agent for a limited time, so it can be debugged. " +
				"An agent whose retention is \"none\" stores nothing it says, so there is no transcript to read when it misbehaves. " +
				"op=set with an agent and an until (an RFC 3339 time, at most 24 hours ahead) makes runs of that agent started before then ordinary stored runs; setting one for an agent replaces the last. " +
				"op=clear with an agent ends it early. op=list (default) returns the overrides in force. " +
				"It lifts a mode that came from the agent's definition or from a run request. It NEVER lifts one that a caller's token requires, and it does not lift the mode a sub-agent inherits from a no-trace parent: to store a whole tree, set it on the parent agent and on each child whose own definition says none. " +
				"A run already going keeps the mode it started with. " +
				"For an admin or a tenant operator only. The tenant is your own unless you are an admin and pass another. " +
				"Setting and clearing are written to the audit log, and an override whose audit record cannot be written is not set. " +
				"When the debugging is done, delete the runs made meanwhile with delete_run_tree: the override only stops new runs being stored, it removes nothing. " +
				"Do NOT use it to make an agent no-trace or to change what an agent keeps permanently \u2014 that is the agent's retention setting (agentdef). " +
				"Do NOT use it to read a run that already finished as no-trace: its content was never stored and cannot be recovered.",
			InputSchema: rawJSON(`{
				"type": "object",
				"properties": {
					"op":     {"type": "string", "enum": ["list", "set", "clear"], "description": "list (default), set or clear."},
					"agent":  {"type": "string", "description": "set, clear: the agent whose runs are to be stored."},
					"until":  {"type": "string", "description": "set: when the override stops applying, as an RFC 3339 time (for example 2026-10-12T18:00:00Z). At most 24 hours ahead."},
					"tenant": {"type": "string", "description": "Admin only: whose runs it applies to (set, clear), or which tenant to list. Ignored for a tenant operator, whose overrides are always for its own tenant."}
				}
			}`),
		},
		{
			Name:        "list_runs",
			Description: "Enumerate runs in one of three ways \u2014 pass exactly one of `user_id`, `walk_id` or `parent_run_id`; there is no unfiltered listing of everything in the deployment. With `user_id`: that user's runs, newest first; optional `status` filters to queued / running / completed / failed / cancelled and `limit` (1\u2013200) caps the list. With `walk_id` \u2014 the run_id a team walk returned: the walk's own run and every run it spawned, oldest first, one page at a time; `limit` (1\u20131000, default 100) sizes the page and `cursor` continues from the previous page's `next_cursor`, which is empty on the last page (`status` does not apply). With `parent_run_id` \u2014 any run's run_id: that run's direct children (the runs it started itself, for example through the Agent tool), of every status, oldest first, paged like `walk_id`; the run itself and its grandchildren are not in it. Use it to find runs when you do not already hold an agent_id, or to see every agent one walk ran. Do NOT use it to poll one run you already have a handle for \u2014 get_run answers that directly and more cheaply. It returns run metadata, never transcripts or final text.",
			InputSchema: rawJSON(`{
				"type": "object",
				"properties": {
					"user_id": {"type": "string", "description": "List this user's runs. Exactly one of user_id, walk_id or parent_run_id."},
					"walk_id": {"type": "string", "description": "List this team walk's runs: its own run_id. Exactly one of user_id, walk_id or parent_run_id."},
					"parent_run_id": {"type": "string", "description": "List this run's direct children, of every status. Exactly one of user_id, walk_id or parent_run_id."},
					"status":  {"type": "string", "enum": ["queued", "running", "completed", "failed", "cancelled"], "description": "user_id only. queued: waiting for a run slot."},
					"limit":   {"type": "integer", "minimum": 1, "maximum": 1000, "description": "user_id: 1-200. walk_id and parent_run_id: 1-1000, default 100."},
					"cursor":  {"type": "string", "description": "walk_id and parent_run_id only: the next_cursor of the previous page."}
				}
			}`),
		},
		{
			Name:        "list_walks",
			Description: "List team walks, newest first, one page at a time: find a project's walks without already holding their run ids. Each row is a walk's own run with its `team`, its labels (`parent_context.labels`), its status, where it stands (`team_progress`), which runs in it wait for a person (`needs_person`: a pause, a question, a message or a review, with the run to answer), and `terminal`, the end state it reached. Filter by `labels` (the ones the walk was started with; all must match), `board_chunk_id` (every walk started on that task's chunk, which counts a task's walks), `team` and `statuses`; with no filter it lists every walk you may read. A page can be short or even empty while `next_cursor` is not: only an empty `next_cursor` is the end. Do NOT use it to see the runs inside one walk (list_runs with walk_id) or to poll one walk you hold the run_id of (get_run). It returns no final text.",
			InputSchema: rawJSON(`{
				"type": "object",
				"properties": {
					"labels":   {"type": "object", "additionalProperties": {"type": "string"}, "maxProperties": 8, "description": "Label name to value; a walk must have every one, with exactly that value."},
					"board_chunk_id": {"type": "string", "description": "Only the walks started on this Document chunk (board_chunk_id of teamdef op=run)."},
					"board_scope":    {"type": "string", "enum": ["agent", "user", "tenant"], "description": "The chunk's Document scope. Only with board_chunk_id."},
					"team":     {"type": "string", "description": "Only this team's walks."},
					"statuses": {"type": "array", "items": {"type": "string", "enum": ["queued", "running", "completed", "failed", "cancelled"]}, "description": "Walks in any of these. Omitted: every status."},
					"tenant":   {"type": "string", "description": "Admin only: one tenant's walks. Ignored for everyone else."},
					"limit":    {"type": "integer", "minimum": 1, "maximum": 100, "description": "Page size, default 50."},
					"cursor":   {"type": "string", "description": "The next_cursor of the previous page."}
				}
			}`),
		},

		// --- Agent management ---
		{
			Name:        "register_agent",
			Description: "Define an agent that lives in memory for a TTL \u2014 the quick, disposable way to get an agent running now. Requires `name`, `system_prompt` and `tools`; it survives until the TTL expires or unregister_agent removes it, and it does not outlive the runtime. Write, Edit and Workspace are STRIPPED from the tool list unless the operator set LOOMCYCLE_MCP_ALLOW_PRIVILEGED_TOOLS=1, so ask for them and you may silently get an agent without them \u2014 check what came back. Do NOT use it for an agent you want to keep, version, or hand to someone else: that is agentdef, the durable definition plane with create / fork / promote / retire and content hashes. Rule of thumb: register_agent for a scratch agent inside this session, agentdef for anything that should still exist tomorrow.",
			InputSchema: rawJSON(`{
				"type": "object",
				"required": ["name", "system_prompt", "tools"],
				"properties": {
					"name":          {"type": "string", "pattern": "^[A-Za-z0-9_-]{1,64}$"},
					"system_prompt": {"type": "string", "maxLength": 65536},
					"tools": {"type": "array", "items": {"type": "string"}, "minItems": 1},
					"tier":          {"type": "string", "description": "Model tier to route by. Set either tier or provider/model, not both; a request with both is refused."},
					"provider":      {"type": "string"},
					"model":         {"type": "string"},
					"effort":        {"type": "string", "enum": ["minimal", "low", "medium", "high"]},
					"max_tokens":    {"type": "integer", "minimum": 1},
					"memory_scopes": {"type": "array", "items": {"type": "string"}, "description": "Memory tool scope gate: [agent] and/or [user]. Required for the Memory tool to work."},
					"evaluation_scopes": {"type": "array", "items": {"type": "string"}, "description": "Evaluation tool scope gate, e.g. [submit_self, read_any]."},
					"crypto_scopes": {"type": "array", "items": {"type": "string", "enum": ["agent", "user", "tenant", "run", "-*"]}, "description": "Crypto tool key scopes the agent's key-backed ops may use. Unset grants none (keyless ops only)."}, "restore_scopes": {"type": "array", "items": {"type": "string", "enum": ["agent", "user", "tenant", "-*"]}, "description": "Scopes a run of this agent may restore in: a deleted document (Document restore_document, list_deleted) and a key's previous Memory value (Memory restore). Unset grants none."}, "release_scopes": {"type": "array", "items": {"type": "string", "enum": ["agent", "user", "tenant", "-*"]}, "description": "Scopes a run of this agent may take and delete document releases in (Document take_release, delete_release); the scope's write grant is not enough. Unset grants none."}, "tool_modes": {"type": "object", "additionalProperties": {"type": "string", "enum": ["read", "no_delete"]}, "description": "Narrows a granted tool before its calls run. read: only its read operations, e.g. {\"Document\": \"read\", \"Path\": \"read\"}. no_delete: every operation except the ones that delete stored data, e.g. {\"Document\": \"no_delete\", \"Memory\": \"no_delete\"}. Document takes read or no_delete, Path read, Memory no_delete; each must be in tools. Unset = every tool whole."},
					"git_remote": {"type": "array", "items": {"type": "string", "enum": ["fetch", "push"]}, "description": "Which network operations the agent's Git tool may perform: [fetch] (clone, fetch, pull, ls_remote) or [fetch, push]. Unset or [] = none (local repositories only); push needs fetch."}, "document_sync": {"type": "array", "items": {"type": "string", "enum": ["pull", "push"]}, "description": "Directions a run of this agent may bind a document to an outside copy and sync it in (Document set_remote, sync, diff_remote, unbind); a binding of direction both needs both. Unset or [] = none."}, "workspace": {"type": "object", "additionalProperties": false, "properties": {"ops": {"type": "array", "items": {"type": "string", "enum": ["read", "write", "exec"]}}, "open": {"type": "boolean"}, "share": {"type": "boolean"}, "templates": {"type": "boolean"}, "roots": {"type": "boolean"}, "link": {"type": "boolean"}, "surface": {"type": "boolean"}, "egress": {"type": "array", "items": {"type": "string", "pattern": "^[a-z][a-z0-9-]{0,62}$"}}, "engine": {"type": "string", "enum": ["", "host", "container"]}, "toolchains": {"type": "array", "maxItems": 32, "items": {"type": "string", "pattern": "^[a-z][a-z0-9.+_-]{0,31}$"}}}, "description": "The agent's workspace grant: ops (a subset of read, write, exec), open (may open workspaces of its own), share (may share a workspace it owns with another run of its user), templates (may save and delete workspace templates), roots (may open a workspace on a folder of its user's own machine, offered by their personal worker), link (may declare channels on a workspace it opens, through which the workspace's applications message it; needs workspace.link on), surface (may open a FluidUI surface, a page the runtime renders from the agent's UI tree whose events reach the run; needs link and expose too, and workspace.surface on), egress (the names of the egress routes a workspace it opens may reach the network through, e.g. [pypi, pypi-files]; unset = none), engine (the least isolating engine it accepts: host or container; unset = any) and toolchains (required on every workspace it opens, added to what it asks for, e.g. [cpp, cmake]; unset = none). Unset = no workspace access. A sub-agent holds only what its parent also holds."},
					"statement_methods": {"type": "array", "items": {"type": "string", "enum": ["rule", "extractor", "judge", "link", "remember"]}, "description": "What the agent's runs may do with document statements. rule (its code found the relation), extractor (a model it drives found it) and judge (it records the judge's verdicts) are for a provider: code-js agent only. link: its link_chunks in the tenant scope is asserted rather than filed for review. remember: it may call Document remember. Unset or [] = none."}, "webhooks": {"type": "array", "maxItems": 64, "items": {"type": "string", "pattern": "^[a-z][a-z0-9-]{0,62}$"}, "description": "The outbound webhooks the agent's Webhook tool may call, by exact name (each an OutboundWebhookDef). Unset or [] = none. A member may grant none; an in-run author only names its own run holds."},
					"max_iterations": {"type": "integer", "minimum": 1, "description": "Cap on provider calls per run. 0 = loop default (16)."},
					"channels": {"type": "object", "description": "Channel tool ACL.", "properties": {"publish": {"type": "array", "items": {"type": "string"}}, "subscribe": {"type": "array", "items": {"type": "string"}}, "listen": {"type": "array", "items": {"type": "string"}, "description": "Channels a run of the agent may listen to: a message there can start a turn of the run."}}},
					"interruption": {"type": "object", "description": "Interruption tool gate. enabled MUST be true for the tool to work.", "properties": {"enabled": {"type": "boolean"}, "kinds": {"type": "array", "items": {"type": "string"}}, "max_pending": {"type": "integer"}}},
					"description":   {"type": "string"},
					"ttl_seconds":   {"type": "integer", "description": "TTL in seconds. 0 = env default (24h). -1 = no expiry."}
				}
			}`),
		},
		{
			Name:        "unregister_agent",
			Description: "Remove a dynamic agent registered with register_agent. Idempotent \u2014 removing an unknown name is not an error. Static agents defined in the operator's yaml CANNOT be removed this way and are refused. Use it to clean up a scratch agent before its TTL expires. Do NOT use it to retire a durable definition \u2014 that is agentdef op=retire, which versions the change instead of dropping it. Only an operator, or the user who registered an agent, may remove it. Runs already in flight are not cancelled by this; use cancel_run for those.",
			InputSchema: rawJSON(`{
				"type": "object",
				"required": ["name"],
				"properties": {"name": {"type": "string"}}
			}`),
		},
		{
			Name:        "list_agents",
			Description: "List the static agents of the operator's yaml and the dynamic ones made with register_agent and still alive under a TTL: those of your tenant and the shared ones, which are registered with no tenant (an admin sees every tenant's). At most 200 dynamic ones, newest first. Use it to find `agent` values for spawn_run. It is not all of them: an agent created with agentdef is NOT listed, though spawn_run runs it by name. Nor is it a promise: static agents are listed even when your access rules refuse you a run of them. Do NOT use it to inspect ONE agent's definition \u2014 that is agentdef op=get, which returns the versioned body and its content hash. A dynamic agent disappears from this list when its TTL expires, so a name that worked earlier in a long session may be gone.",
			InputSchema: rawJSON(`{
				"type": "object",
				"properties": {
					"include_dynamic": {"type": "boolean", "default": true}
				}
			}`),
		},

		// --- Builtin wrappers ---
		// Each delegates 1:1 to the underlying builtin tool, and advertises
		// that tool's own discriminated-op input schema via builtinSchema()
		// — clients see the real `op` enum + properties, and the schema
		// can't drift from the validation the agent loop applies.
		{
			Name:        "memory",
			Description: "Memory tool ops. Families: key/value (get/set/delete/list/incr/merge/append_dedupe/bounded_list/search/restore — a set over a value or a delete keeps the value it replaced as the key's one previous value: get with previous true reads it, restore swaps it back); memory-layer (add/recall \u2014 add enqueues for background consolidation, recall needs an embedder + vector store); SQL (sql_query/sql_exec/sql_begin/sql_commit/sql_rollback \u2014 a per-scope SQL database, gated separately by sql_scopes); placement (which scope a batch of {type, subject} facts belongs in, from the operator's per-type declaration on the tenant ontology \u2014 it DECIDES and never writes, so a caller that stores a fact in more than one place can ask once and put both halves together); consolidation (cursor_get/cursor_scan/cursor_lease/cursor_advance/cursor_release/supersede/pending_drain/pending_ack \u2014 background memory consolidation, gated separately by a dedicated grant; supersede retires a fact in BOTH the k/v plane and the fact graph in one call, and takes an optional superseded_by naming the fact that replaces it). Do NOT use it for anything you want back as structured prose with sections, links or citations \u2014 that is the document tool. Do NOT use it to browse by name: memory is keyed, and path is what resolves a human-readable path. Three tools share this ground and the split is by SHAPE, not by topic: memory stores values and facts you look up by key or by meaning; document stores structured, chunked prose you navigate and cite; path is only the NAMING layer over both \u2014 it resolves a human-readable path to a thing and never reads its content. The op enum in the input schema is authoritative; the families above group it.",
			InputSchema: builtinSchema("memory"),
		},
		{
			Name:        "channel",
			Description: "Send and receive messages on an operator-declared channel \u2014 loomcycle's durable queue between agents and runs. One tool, all ops: publish, subscribe, peek, ack, release, await, broadcast, list_channels. listen and unlisten are refused here (not_top_level): only a top-level run listens to a channel, with the in-run Channel tool. Every op takes `channel` plus `scope` ('global' or 'user'); `scope_id` is REQUIRED and is the user_id when scope='user'. await is a multi-channel fan-in barrier (any / all / at_least N, or a timeout) and does NOT commit a cursor; broadcast sends one payload to N channels with an atomic permission pre-flight; release hands over the oldest `count` (default 1) messages held on a hold: channel. USE THIS unless you specifically want a single-purpose tool: await, broadcast and release exist ONLY here \u2014 publish_channel / subscribe_channel / peek_channel / ack_channel are narrower twins of four of these ops and nothing more. Do NOT use it to create, edit or purge a channel itself \u2014 that is channeldef. Publishing to a channel the operator never declared is refused; it does not create one.",
			InputSchema: builtinSchema("channel"),
		},
		{
			Name:        "channeldef",
			Description: "Create, update, delete or purge the channel DEFINITION \u2014 the channel substrate's admin CRUD, twin of the REST /v1/_channels surface. Ops: create, update, delete, purge. This is the plane that decides which channels exist and how they behave; it does not move messages. Channels declared in the operator's yaml are IMMUTABLE here: create, update and delete on one return channel_yaml_immutable. `purge` is the exception \u2014 it clears buffered messages without touching the definition, and is allowed on ANY channel including yaml-declared ones. Do NOT use it to publish or read messages: that is `channel`, or the publish/subscribe/peek/ack tools. Note the asymmetry before reaching for it: `purge` DISCARDS buffered messages irreversibly, while `delete` removes a runtime-declared channel entirely.",
			InputSchema: rawJSON(`{
				"type": "object",
				"required": ["op", "name"],
				"properties": {
					"op":           {"type": "string", "enum": ["create", "update", "delete", "purge"], "description": "Which admin operation to perform. purge clears buffered messages (allowed on yaml channels); create/update/delete mutate the definition (runtime channels only)."},
					"name":         {"type": "string", "description": "Channel name (required for all ops)."},
					"description":  {"type": "string"},
					"scope":        {"type": "string", "enum": ["global", "tenant", "agent", "user"], "description": "create only. Default global. tenant: shared across your tenant."},
					"semantic":     {"type": "string", "enum": ["queue", "topic"], "description": "Default queue."},
					"default_ttl":  {"type": "integer", "description": "Per-message TTL seconds. 0 = no TTL."},
					"max_messages": {"type": "integer", "description": "Bounded-queue cap. 0 = unbounded."},
					"hold":         {"type": "boolean", "description": "Breakpoint: publishes are stored but never delivered until released (POST /v1/_channels/{name}/release, or Channel op=release)."},
					"publisher":    {"type": "string", "description": "create only. Free-form attribution."},
					"hooks":        {"type": "object", "description": "Hooks that decide each message published to the channel before any reader sees it: {\"channel_publish\": [entries]}, each a HookDef name (event channel_publish) or an inline webhook {name, url, fail_mode, timeout_ms, headers}. Runs in order; a hook may deliver, rewrite or drop a message, and delivery order may differ from publish order. On update, {} removes them. Refused unless the server runs channel hooks.", "properties": {"channel_publish": {"type": "array"}}, "additionalProperties": false},
					"webhooks":     {"type": "array", "maxItems": 8, "items": {"type": "object", "required": ["name"], "properties": {"name": {"type": "string"}, "params": {"type": "object", "additionalProperties": {"type": ["string", "number", "boolean"]}}}, "additionalProperties": false}, "description": "Outbound webhooks each message published to the channel is delivered to, through the outbox (no agent in between): [{name, params}], name an OutboundWebhookDef that allows send, params literal values for its parameters. On a tenant-scope channel (or the operator's own global channel) the name resolves at tenant level and must be defined there; on a user-scope channel each user's messages go to that user's own webhook of the name, else the tenant's (a name defined only per user is accepted). Agent-scope channels cannot be bound. The body sent is {channel, message_id, published_at, payload}. New messages only, unordered. On update, [] removes them and absent leaves them."}
				}
			}`),
		},
		{
			Name:        "agentdef",
			Description: "Author and version a DURABLE agent definition \u2014 the system prompt, tool grant, model tier and policy the runtime resolves when someone runs that agent by name. Ops: create, fork, get, list, promote, retire. Definitions are VERSIONED and immutable: create and fork each mint a new version rather than editing one, and promote decides which version the runtime actually serves. fork starts from an existing version, so it is the way to change a def; retire stops a version being served without deleting its history; retire with name instead of def_id retires every live version of the name in your tenant at once and frees the name for a new create (refused for a static agent). Confined to your own tenant: rows are stamped from your token, and another tenant's def reads back as not-found rather than forbidden. get and list also return shared definitions (made with no tenant), marked \"shared\": true: you may read and fork them, but only an admin token may retire or promote them. A run resolves the name by its ACTIVE POINTER, not by the newest version: create promotes by default (fork does not), creating content identical to the active version returns its def_id instead of a new version, and earlier versions stay live until retired \u2014 pass retire_others: true on create or promote to retire every other live version of the name in your tenant in the same step. You cannot widen your own reach with it: the `tools` you give an agent must be a subset of what YOUR token already holds, and a create that tries is refused rather than trimmed. Do NOT use it for a throwaway agent you only need in this session \u2014 register_agent is the TTL-scoped scratch version and needs no promote. Do NOT use it to RUN anything: spawn_run does that, by name.",
			InputSchema: builtinSchema("agentdef"),
		},
		{
			Name:        "skilldef",
			Description: "Author and version a durable SKILL \u2014 a named, reusable block of instructions an agent pulls in with the Skill tool, rather than a whole agent. Ops: create, fork, get, list, promote, retire. Same lifecycle as agentdef: Definitions are VERSIONED and immutable: create and fork each mint a new version rather than editing one, and promote decides which version the runtime actually serves. Confined to your own tenant: rows are stamped from your token, and another tenant's def reads back as not-found rather than forbidden. get and list also return shared definitions (made with no tenant), marked \"shared\": true: you may read and fork them, but only an admin token may retire or promote them. A skill cannot widen the agent that loads it \u2014 the tools a skill declares must be within the agent's own grant, and a skill asking for more is refused at call time, not silently trimmed. Do NOT use it for something that needs its own prompt, model or tool grant: that is an agent, so use agentdef. Rule of thumb: a skill is a procedure many agents can share; an agent is who is following it.",
			InputSchema: builtinSchema("skilldef"),
		},
		{
			Name:        "teamdef",
			Description: "Author and version a TEAM \u2014 a workflow expressed as a state machine of agent nodes and the transitions between them. Ops: create, fork, get, list, promote, retire, delete, verify, render_diagram, run. Definitions are VERSIONED and immutable: create and fork each mint a new version rather than editing one, and promote decides which version the runtime actually serves. Confined to your own tenant: rows are stamped from your token, and another tenant's def reads back as not-found rather than forbidden. get and list also return shared definitions (made with no tenant), marked \"shared\": true: you may read and fork them, but only an admin token may retire or promote them. The graph is validated BEFORE any write, so an unreachable state or a dangling transition is refused rather than stored and discovered at run time; verify re-checks a stored def against the agents and channels it names. Layout colours are excluded from the content hash, so moving a node on a canvas does not fork the definition. Do NOT use it to run one agent \u2014 that is spawn_run; a team is for work that hands off between several. Do NOT use it to fan the SAME agent out over many inputs: spawn_runs does that in one call without a graph. A state of kind decision asks a decision model typed questions and takes the transition its answer selects, with no agent run; a routed answer with no transition is refused at create and fork. run waits for the walk unless mode is \"detach\", which returns its run_id at once; follow it with get_run or list_runs walk_id. A walk that reports to a calling agent's run (poll mode) exists only inside an agent's run, so it is not offered here.",
			InputSchema: teamDefMCPSchema(),
		},
		{
			Name:        "hookdef",
			Description: "Author and version a reusable HOOK \u2014 one gate on an agent: the event it answers (a tool call before or after it runs, or a point in the run such as its start or each finished answer), the tools it matches, its body (a code-js script defining hook(ev), or a webhook URL), its fail mode and timeout. A webhook body may name a credential as its signing_secret: every call is then signed (X-Loomcycle-Signature), so the receiver can verify it came from here. Ops: create, fork, get, list, promote, retire, verify, delete. Definitions are VERSIONED and immutable: create and fork each mint a new version rather than editing one, and promote decides which version is served when a hook is named without a version. Confined to your own tenant: rows are stamped from your token, and another tenant's def reads back as not-found rather than forbidden. A hook definition fires on nothing by itself \u2014 an agent definition, a team definition or a run names it, and that decides which agent it gates. A code-js body is compiled when it is saved, and is refused unless the server enables code hooks. Do NOT use it to change what an agent may do in the first place: that is the agent's own tools and grants (agentdef); a hook narrows or checks calls within them.",
			InputSchema: builtinSchema("hookdef"),
		},
		{
			Name:        "mcpserverdef",
			Description: "Register an external MCP server at runtime so its tools become available to agents here. Ops: create, fork, get, list, promote, retire, rediscover, verify. Definitions are VERSIONED and immutable: create and fork each mint a new version rather than editing one, and promote decides which version the runtime actually serves. rediscover re-reads the server's tool list after it changed; verify checks the definition still resolves. Confined to your own tenant: rows are stamped from your token, and another tenant's def reads back as not-found rather than forbidden. HTTP and Streamable-HTTP servers; a stdio server only where the operator enabled dynamic stdio, and then only an admin outside a run may add one. The URL's hostname must already be on the operator's HTTP host allowlist, so a server on an unlisted host is refused at create rather than failing later at call time. A ${NAME} reference in the url or a header reads the server's environment when it dials, so only an admin may store one: anyone else passes a credential as ${run.credentials.<name>} or $cred:<name> (a $cred:<name> needs a tenant credential of that name whose allowed_urls cover the url), and a new definition holding a ${NAME} is refused at create unless an admin saves it; an older stored one is logged as a warning and the server may be set to refuse to dial it. overlay.binary_results: capture keeps a file the server returns as base64 in its text in the run's inbox instead of handing the base64 to the model; binary_results_min_bytes (default 4096, at least 128, capture only) lowers the shortest string taken for a file, for a server that returns small files. create and fork read the server's tool list and answer discovery {status: ok, skipped or failed, reason}; a failed one still saves the version. A stored credential reads the list as the tenant, never as a user or an agent, and none does under overlay.discovery: anonymous; tool calls use the run's own. overlay.call_timeout_seconds (1 to 3600) is how long one tool call to the server may take; left out, 5 minutes for an http server. overlay.image_results: model also shows a picture the server returns to a model that can see images, where inbox (the default) only keeps it and hands the model a reference. Do NOT use it to grant an agent those tools: registering the server publishes them, and the agent's own `tools` list still has to name them.",
			InputSchema: builtinSchema("mcpserverdef"),
		},
		{
			Name:        "scheduledef",
			Description: "Author and version a SCHEDULE \u2014 a recurring run of an agent, owned by a user. Ops: create, fork, get, list, retire. Versioned like the other defs, but forks AUTO-PROMOTE by default: there is no separate promote step here, so a fork goes live immediately. That differs deliberately from agentdef and skilldef, where promote is its own decision. Confined to your own tenant: rows are stamped from your token, and another tenant's def reads back as not-found rather than forbidden. The definition's tenant_id, where its fired runs execute, defaults to yours and may name only your own tenant unless you are an admin. Do NOT use it to run something once, now \u2014 that is spawn_run. Retiring a schedule stops future fires; it does not cancel a run already in flight, which is cancel_run. A schedule restored from a snapshot without its literal credentials carries capture_disabled and stays disabled until a fork re-supplies every listed key: a non-blank user_credentials value, or a user_credentials_from_env variable on LOOMCYCLE_SCHEDULER_ENV_ALLOWLIST that is set. The fork's result lists any key still missing in disabled_until_credentials_supplied, and unusable_credentials says why.",
			InputSchema: builtinSchema("scheduledef"),
		},
		{
			Name:        "a2aservercarddef",
			Description: "Author and version an A2A SERVER CARD \u2014 how this deployment advertises itself to other agent platforms that speak agent-to-agent. Ops: create, fork, get, list, retire. Definitions are VERSIONED and immutable: create and fork each mint a new version rather than editing one, and promote decides which version the runtime actually serves. Confined to your own tenant: rows are stamped from your token, and another tenant's def reads back as not-found rather than forbidden. This is the OUTWARD-facing half: what peers discover about us. Do NOT use it to describe a peer you want to call \u2014 that is a2aagentdef, the inward-facing half. Getting these the wrong way round is the usual mistake.",
			InputSchema: builtinSchema("a2aservercarddef"),
		},
		{
			Name:        "a2aagentdef",
			Description: "Author and version an A2A PEER \u2014 a remote agent on another platform that agents here can call. Ops: create, fork, get, list, retire. Definitions are VERSIONED and immutable: create and fork each mint a new version rather than editing one, and promote decides which version the runtime actually serves. Confined to your own tenant: rows are stamped from your token, and another tenant's def reads back as not-found rather than forbidden. This is the INWARD-facing half: who we can reach. Do NOT use it to publish how others reach US \u2014 that is a2aservercarddef. Registering a peer makes it addressable; it does not grant any particular agent permission to call it.",
			InputSchema: builtinSchema("a2aagentdef"),
		},
		{
			Name:        "webhookdef",
			Description: "Author and version an INBOUND WEBHOOK \u2014 an external HTTP callback that starts a run here. Ops: create, fork, get, list, retire. Definitions are VERSIONED and immutable: create and fork each mint a new version rather than editing one, and promote decides which version the runtime actually serves. Confined to your own tenant: rows are stamped from your token, and another tenant's def reads back as not-found rather than forbidden. The definition's tenant_id, where its spawned runs execute, defaults to yours and may name only your own tenant unless you are an admin. Webhooks declared in the operator's yaml are immutable ground truth and cannot be edited through this tool; what you author here is the derived runtime layer beside them. Do NOT use it to CALL an outbound endpoint \u2014 that is the HTTP tool; this is the door inward. Retiring one stops it accepting deliveries; it does not remove runs it already started. A webhook restored from a snapshot without its literal credentials carries capture_disabled and answers 404 until a fork re-supplies every listed key: a non-blank user_credentials value, or a user_credentials_from_env variable that is allowlisted (LOOMCYCLE_WEBHOOKS_ENV_ALLOWLIST or LOOMCYCLE_SCHEDULER_ENV_ALLOWLIST) and set. The fork's result lists any key still missing in disabled_until_credentials_supplied, and unusable_credentials says why. A fork merges the credential maps key by key with the parent's. get also returns status.deliveries: how the webhook's deliveries ended (accepted, duplicate, ping, ignored, filtered, refused by reason), summed over every replica and up to 30 seconds behind.",
			InputSchema: builtinSchema("webhookdef"),
		},
		{
			Name:        "memorybackenddef",
			Description: "Author and version a named MEMORY BACKEND \u2014 where an agent's memory is stored and how it is retrieved. Ops: create, fork, get, list, retire. Definitions are VERSIONED and immutable: create and fork each mint a new version rather than editing one, and promote decides which version the runtime actually serves. Confined to your own tenant: rows are stamped from your token, and another tenant's def reads back as not-found rather than forbidden. Backends declared in the operator's yaml are immutable ground truth; what you author here is the derived runtime layer beside them. Do NOT use it to read or write memory CONTENT \u2014 that is the memory tool. This decides where the content lives, not what is in it. Repointing an agent at a different backend does not migrate anything that was already stored. A remote backend authored here may not name a private, loopback or metadata IP as its base_url, and reaches a private-network host only when the operator lists that hostname in LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST; yaml-declared backends keep their own host.",
			InputSchema: builtinSchema("memorybackenddef"),
		},
		{
			Name:        "documentsourcedef",
			Description: "Author and version a named DOCUMENT SOURCE \u2014 a peer loomcycle whose documents can be pulled into this one, or (kind git) a git repository whose files documents are synced with. Ops: create, fork, get, list, retire. Definitions are VERSIONED and immutable: create and fork each mint a new version rather than editing one, and promote decides which version the runtime actually serves. Confined to your own tenant: rows are stamped from your token, and another tenant's def reads back as not-found rather than forbidden. Sources declared in the operator's yaml are immutable ground truth; what you author here is the derived runtime layer. Defining a source only makes it NAMEABLE \u2014 the document tool's set_remote binds a document to it and sync moves the content; nothing syncs because a source exists. Do NOT use it to read documents: that is the document tool. A source authored here may not name a private, loopback or metadata IP as its base_url, and reaches a private-network host only when the operator lists that hostname in LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST; yaml-declared sources keep their own host.",
			InputSchema: builtinSchema("documentsourcedef"),
		},
		{
			Name:        "operatortokendef",
			Description: "Mint, rotate and retire BEARER TOKENS, each bound to an authoritative principal \u2014 a tenant, a subject, and the scopes it may use. Ops: create, rotate, retire, get, list. ADMIN ONLY: tokens have no tenant dimension to confine them to, so a tenant or user token will not see this tool at all. THE PLAINTEXT IS SHOWN ONCE, on create and on rotate, and cannot be retrieved afterwards \u2014 capture it immediately or rotate again. get and list return metadata only. rotate issues a new secret for the same principal; retire revokes one. Do NOT use it to change what an existing token may do: scopes are bound at mint time, so authorising differently means minting a new token and retiring the old one. A workspace worker's token holds workers:attach and nothing else; it serves its tenant_id's runs, or every tenant's with worker_shared: true, which only an admin may set, or with worker_personal: true (admin only, workspace.personal_workers on) only subject's runs, a user's own machine as a worker.",
			InputSchema: builtinSchema("operatortokendef"),
		},
		{
			Name:        "volumedef",
			Description: "Provision a filesystem VOLUME an agent can read and write \u2014 the storage behind the Read, Write, Edit, Glob and Grep tools. Ops: create, get, list, delete, purge, set_mode. Unlike the other def tools these are HANDLES, not versions: there is no fork and no promote, and create/delete simply add and remove. Confined to your own tenant: rows are stamped from your token, and another tenant's def reads back as not-found rather than forbidden. You supply a NAME and a MODE only \u2014 never a host path. The runtime derives the location inside an operator-blessed parent, so a volume cannot be pointed at arbitrary storage. delete and purge are NOT the same and the difference is unrecoverable: delete unmaps the volume and LEAVES the files; purge removes the row AND deletes the directory tree. set_mode makes a run's ephemeral volume read-only and works only from inside that run, so a call from here is refused; the same goes for create with a git source, which fills a run's ephemeral volume. Do NOT use it to read or write file contents \u2014 that is the Read and Write tools, once an agent is bound to the volume.",
			InputSchema: builtinSchema("volumedef"),
		},
		{
			// Keep this op list in step with the tool's `op` enum:
			// TestToolSurface_DescriptionsListEveryOp checks it.
			Name:        "credentialdef",
			Description: "Store a named API secret that agents can USE without ever seeing it. Ops: create, get, list, delete, set_lend_to, for crypto keys generate, rotate, set_min_version, delete_version, export_key, import_key, and for OAuth credentials oauth_connect_start, oauth_connect_status, oauth_disconnect. Secrets are encrypted at rest and referenced elsewhere as $cred:<name>, resolved server-side at call time \u2014 the model receives the reference, never the value. Scope is tenant (shared by everyone in it), user (keyed to YOUR subject \u2014 a personal bot token, say) or agent. Confined to your own tenant: rows are stamped from your token, and another tenant's def reads back as not-found rather than forbidden. get and list return METADATA ONLY: name, scope, timestamps. There is no op that reads a secret back, by design, so record it elsewhere if you need it again. Requires the deployment to have a secret key configured; without one, create is refused rather than storing anything in the clear. A crypto key (create with usage crypto, or generate) is a key the Crypto tool uses: never sent anywhere, its material never returned. It can instead reference a key held in Vault Transit, AWS KMS or Google Cloud KMS (create with backend and external); that key is rotated and retired in the KMS. An OAuth credential (create with usage oauth and an oauth object naming the resource, an MCP server's https URL) connects to that server's OAuth authorization server: oauth_connect_start returns a code and a URL for its owner to approve (the device flow) or an authorization_url to open in a browser signed in to the Web UI (the code flow, the default for a client registered by hand: oauth.client.registration static with client_id and a write-only client_secret), oauth_connect_status reports the state, oauth_disconnect revokes it; other config names it as $oauth:<name>, and the runtime sends a fresh access token that nobody sees. An operator may place a secret for a named user or agent of its tenant (create, delete and list with scope_id, and allowed_urls on create): it records placed_by, resolves for that user's or agent's runs as their own, and never overwrites a credential its owner wrote. lend_to on an agent-scope secret (create, or set_lend_to without the value) lends it to the child agents that agent starts in a run with no person behind it, within its spawn list; get and list return it. Only whoever may write the credential sets it: the agent for its own, the placer (scope_id, outside a run) for a placed one. Do NOT use it for non-secret configuration \u2014 anything you would be happy to read back belongs in the definition that uses it.",
			InputSchema: builtinSchema("credentialdef"),
		},
		{
			// The Crypto tool outside a run. Keep this op list in step with the
			// tool's `op` enum: TestToolSurface_DescriptionsListEveryOp checks it.
			Name:        "crypto",
			Description: "Encrypt, decrypt, sign, verify, MAC, one-time codes, password hashes, hashing and random values with keys the RUNTIME holds, outside any run — for an operator or a service, such as a backend that seals a field before writing it to its own database. Ops: encrypt, decrypt, rewrap, mac, verify_mac, sign, verify, public_key, totp, hash, random, hash_password, verify_password. encrypt with public_key seals to someone else's ML-KEM hybrid, X25519 or RSA key as a JWE, with no key of yours. rewrap with to_key moves a ciphertext to another crypto key without showing you the plaintext. from and to are refused here (they read an agent's stores, and there is no agent). You name a key; its material is never returned. The keys you can use are your tenant's and your OWN user keys — crypto keys or credentials stored with credentialdef at scope tenant or user — never an agent's, which belong to that agent's runs, and there are no run credentials outside a run. A value sealed here decrypts in your tenant's runs, and the reverse. `tenant` is ADMIN ONLY: an admin may name another tenant to use that tenant's keys (and then no user keys); any other token naming a tenant not its own is refused, so leave it out. A failed decrypt or verify is deliberately opaque: it does not say whether the key, the context or the data was wrong. Needs substrate:tenant — a tenant's members do not see this tool. Each call takes one from the token's run rate when it has one; past it the call is refused with when to retry. Do NOT use it to create or store a key — that is credentialdef — and do NOT use it to give a run's agent cryptography: list Crypto in the agent's tools instead.",
			InputSchema: cryptoMCPSchema(),
		},
		{
			Name:        "file",
			Description: fileMCPDescription,
			InputSchema: fileMCPSchema(),
		},
		{
			Name:        "path",
			Description: "Resolve, list and reorganise human-readable PATHS over your memory entries, volume mounts and documents \u2014 a naming layer, not a store. Ops: resolve, ls, stat, mkdir, mv, rm. Takes `op` and `path`; scope is agent, user or tenant (default agent) and tenant-isolated. Segments are limited to [a-zA-Z0-9._-] and \"..\" is refused, so a path cannot climb out of its scope. Directories are implicit \u2014 a path exists when something is named at it \u2014 so mkdir is only needed to keep an EMPTY directory. Use it to BROWSE (what is under /docs?) or to rename and move without touching content. Do NOT use it to read or write what a name points at: resolve the path, then use document for a document, memory for a memory entry, or the file tools for a volume. `rm` removes the NAME only \u2014 the thing it pointed at still exists and is still reachable by id, so this is not a delete. In the tenant scope /taxonomies is a read-only mount: each taxonomy of the ontology as folders of its concepts, holding the documents placed on them; walk it with ls and resolve like any folder. Three tools share this ground and the split is by SHAPE, not by topic: memory stores values and facts you look up by key or by meaning; document stores structured, chunked prose you navigate and cite; path is only the NAMING layer over both \u2014 it resolves a human-readable path to a thing and never reads its content. When you mention a document in your answer, link it as [title](loom:doc/<document_id>) with the document_id this tool resolved, adding ?scope=tenant or ?scope=agent when it is not in the user scope (help topic Document/citing).",
			InputSchema: builtinSchema("path"),
		},
		{
			Name: "document",
			// Keep this op list in step with the `op` enum in documentInputSchema — the
			// schema is generated from the tool, this prose is not, and it had drifted
			// ten ops behind (the whole entity tier, set_path, reorder_chunk, the image
			// assets and the Markdown round-trip were all callable but unadvertised).
			// A model reads this description; an under-advertised op is one it will not
			// reach for. Same failure as a hand-written tool inventory beside the list
			// it describes.
			Description: "Document tool ops \u2014 documents (create_document/get_document/query_documents/documents_summary/delete_document/set_path; a caller's delete_document or delete_chunk is recoverable for the operator's window (storage.deleted_retention_days), list_deleted shows what is and restore_document brings it back, both under the agent's restore_scopes; take_release records a set of documents (under_path or document_ids) as a named, immutable release, refused whole when the caller may not read every document of it, list_releases and get_release read the headers, release_snapshot reads one in graph_snapshot's shape paged by whole documents, get_chunk, get_document and export_md with release read one chunk, document or its Markdown as recorded, release_diff compares two releases or one with the live set (to_release current) by id, delete_release removes one, take and delete in a run only under the agent's release_scopes; copy_documents copies a set of documents into another scope with their history, tags, images and the relations between them, a dry run unless dry_run is false, and with from_release copies them as a release recorded them (a fork from a mark); move_documents moves a set of documents into another scope keeping every id, a dry run unless dry_run is false, which then needs expect_count; find_duplicates finds the copies in a set of documents by the same text or the same title and points each at its original, a report unless propose is true, which files a duplicate_of proposal per pair; mark_source marks an imported document's source present, removed or trashed, tagging a gone one source/removed, for an operator or a run granted statement_methods), a scope-wide snapshot (graph_snapshot — every document, chunk tree, relation and Path name as columns, paged by whole documents, leaving out what the caller may not read; include projection adds the 3D map of the chunks, and with lens (tenant scope) the map of the documents in that lens of the ontology instead; include projection for each chunk's place on the scope's 3D map by meaning),chunks (create_chunk/get_chunk/update_chunk/delete_chunk/move_chunk/reorder_chunk; an entry of the tenant ontology that something rests on is renamed, retired, moved under another parent or has any directive changed only with plan_fingerprint, the fingerprint of a plan of the change, and renaming a class something rests on starts the rename job, which rewrites its stored rows (refused rename_job_pending where the job cannot carry it yet); lineage steps up from a chunk to its sections, document and folders, each with its brief, in one call), facts (upsert_chunk/supersede_chunk/graph_recall/list_facts/judge_fact/verbatim_answer/verification_stats/remember), the ontology (propose_entity — with section=schemes and concepts, a whole new scheme as one proposal; with change=edit|retire and entry, a change to an entry in force or its retirement; import_scheme files a published classification, a Markdown outline or SKOS RDF/XML, as one proposed scheme with @origin adopted; propose_subject), links (link_chunks/unlink_chunks/get_edges/get_edge/backlinks/related/unlinked_mentions), statements under review (propose_statement/list_statements; accept_statement/reject_statement are an operator\u0027s ruling; maintain_statement is the upkeep a granted code agent or an operator does \u2014 verify, expire, demote, merge, mark or re-point evidence, flag \u2014 never asserting or deleting; judge_statements records a judge agent's verdicts and is refused outside its run), editions (resolve_anchor; import_md reimport:true; extract_citations), classification (classify; accept_classification is an operator\u0027s ruling), a pass's scope lease (lease/release), annotations — a brief and an abstract per section and document, beside the content (set_annotation/get_annotation/annotation_inputs/list_annotations/delete_annotation; with_summary on the reads adds them to each row; search annotations:include|only ranks them, for questions about the corpus as a whole), the ontology in force (describe_ontology; with_stats adds the stored node statistics of its concepts and document classes; with_questions lists the competency questions as declared, an operator's read refused from a run), what the corpus uses and the ontology does not declare (ontology_signals — an operator's read, tenant scope: the types on documents, chunks and facts no class declares, the relation kinds no relation declares, and the statements of a declared kind marked ontology_valid:false by kind and the two ends' types; counts over every scope of the tenant, sample ids from the tenant scope, never a title or a body), node statistics (node_stats — an operator's or a granted pass: mode report lists the stale nodes and series periods, mode compute stores them, mode misfits lists the documents nearer a sibling concept than their own and with propose files subject proposals, mode growth ranks concepts by recent growth and lists quiet nodes and rising unplaced periods, mode split lists recurring groups of a concept's members or a scheme's unplaced things as candidate new concepts and sibling concepts to merge, and with propose files them as proposals, mode assign compares each document with one level's centroids at a time and reports the margin of the nearest over the second and its agreement with the live placements by margin bucket, and with propose files subject proposals where the margin clears the level's threshold), a draft taxonomy from clusters (cluster — an operator's or a granted pass, tenant scope: the documents in one lens clustered into a tree of stable clusters with their exemplars, terms and overlap with the schemes, written as an inert draft document at /taxonomies/.drafts/<name>, nothing with dry_run; cluster_edit merges, moves, splits or renames a draft's clusters keeping their members and centroids, and a plain delete_chunk or move_chunk of one is refused use_cluster_edit), the taxonomy's series (measure — count, share, shift and unplaced per node and period; shown_at reads them as stored then, compare orders concepts by share change; a measure the ontology declares by its name, for members of its @acl group, explain showing one point term by term), the policy its concepts set on a document (effective_policy — retention and groups, reported only, nothing enforced), where one document is placed (memberships — its class chain, its concepts per taxonomy with each placement and the broader concepts they imply, and its folders; get_document with_memberships adds the same; lineage with_memberships adds a chunk's class chain and concept chains, each node with its brief), the lowest node of each view covering most of a set of documents or of a query's top hits (place — per taxonomy and for the class tree, with its brief and the share; search facets with baseline add each value's share of the readable corpus), tags (add_tags/remove_tags/list_tags), history (history/get_version/diff), types (define_type/list_types), assets (set_asset/get_asset), search (query_chunks/search), import/export (export_md/import_md/export_canvas/import_canvas), and federation (set_remote/sync/diff_remote/list_bindings/get_binding/unbind; a git binding syncs in both directions with a three-way merge by part, and list_conflicts/resolve_conflict read and settle the parts both sides changed). Chunked-graph documents \u2014 each chunk is a first-class unit (UUID, hierarchy, type, fields, edges, Markdown body). upsert_chunk/supersede_chunk/graph_recall add a bi-temporal fact tier: write by natural_key, correct without deleting, and recall across relations as of a past instant. remember stores a statement a PERSON supplied as a fact that cites ITSELF: the text becomes both the claim and its source span, filed as evidential. Additive only \u2014 it is never a way to delete. verbatim_answer answers a LOOKUP question with a stored fact quoted verbatim plus its source span and no generated text, returning one only when a single verified fact clearly matches (every ambiguity resolves to no answer, with the reason). judge_fact records whether a fact is SUPPORTED by the source span recorded on it; an unsupported fact is withheld from the fact surfaces rather than deleted, and stays readable with include_refuted. propose_entity SUGGESTS an entity type (or a concept, or a whole scheme) for the tenant ontology, import_scheme files a published scheme the same way, and propose_subject suggests a SUBJECT the tenant does not know yet: what any of them files is inert until an operator accepts it, and they are the only way an agent may touch the ontology document. A proposed subject changes nothing until adoption \u2014 facts about it stay in the scope that learned them, which is why proposing is safe from a transcript and minting is not. set_remote binds this document to a peer loomcycle declared in the operator's document_sources; sync then reconciles keyed chunks with that peer by natural_key \u2014 body, tags, hierarchy, and manual links \u2014 direction pull (default) copies the peer's chunks in, push writes this document's chunks up to the peer; diff_remote is the read-only dry-run. A binding records who made it, and every sync checks again that this subject may still sync and write the document; get_binding and list_bindings read bindings, unbind ends one and never touches the remote. In a run, set_remote, sync, diff_remote and unbind (of a document or a folder) need the agent's document_sync grant to list the binding's direction. A git source binds a document to a file (remote_ref <branch>:<path>) or, with under_path, a folder to a directory; its sync goes one direction at a time by part, against what both sides held at the last sync, and reports a part both sides changed instead of writing it. Requires SQL Memory. Scope agent/user/tenant (tenant = shared across the whole tenant, and requires BOTH memory_scopes and sql_scopes to grant it); tenant-isolated. Do NOT use it as a key/value store, or for a fact you only ever fetch by key \u2014 that is memory, and a document carries structure you would not be using. Do NOT use it to look a document up by human-readable path \u2014 resolve the path with the path tool, then come here with the id. Three tools share this ground and the split is by SHAPE, not by topic: memory stores values and facts you look up by key or by meaning; document stores structured, chunked prose you navigate and cite; path is only the NAMING layer over both \u2014 it resolves a human-readable path to a thing and never reads its content. When you mention a document or chunk in your answer, link it as [title](loom:doc/<document_id>) or [title](loom:chunk/<chunk_id>), adding ?scope=tenant or ?scope=agent when it is not in the user scope, with the ids copied exactly from this tool's output, never invented (help topic Document/citing).",
			InputSchema: builtinSchema("document"),
		},
		{
			Name:        "decision",
			Description: decisionDescription(),
			InputSchema: builtinSchema("decision"),
		},
		{
			Name:        "history",
			Description: "Browse, search and annotate past CHATS \u2014 a chat being one conversation session, with its own transcript and token/cost/run totals. Ops: list, get, search, rename, annotate, pin, archive, recap, resume, related, window. `search` matches the chat's TITLE by default, which is usually auto-generated \u2014 pass match:\"content\" to search what was actually SAID in your own turns instead, which is what you want when you remember the conversation but not what it was called. Owner scope is self, user, tenant or global (global is admin only), resolved server-side from your identity, so a cross-scope read folds to an opaque not-found rather than a refusal that confirms the row exists. Use it to find what was discussed before, across sessions. Do NOT use it to fetch what a RUN did \u2014 a chat groups runs; list_runs and get_run are the run-level view. Do NOT use it as a memory store: renaming, pinning and annotating are metadata about a conversation, not durable facts \u2014 those belong in memory.",
			InputSchema: builtinSchema("history"),
		},
		{
			Name:        "evaluation",
			Description: "Record and read back scores for agent runs \u2014 the feedback loop for judging whether a run or a definition is doing well. Ops: submit (attach a score to a run), get (one evaluation), list_for_run, list_for_def (every score for a definition), aggregate (roll them up). Use it to close the loop: spawn a run, judge the output, submit the verdict, aggregate over a definition to compare versions. Do NOT use it to read what a run PRODUCED \u2014 that is get_run and the run's own surfaces; this holds judgements about runs, not their output. Scores are additive: submitting again records another evaluation rather than replacing the previous one.",
			InputSchema: builtinSchema("evaluation"),
		},
		{
			Name: "context",
			// Hand-written mirror of the Context tool's op list — the InputSchema
			// below is the tool's own, so the enum can't drift, but this string
			// can and did (it omitted `compact` for a whole release line). Keep
			// it in sync with contextInputSchema when adding an op.
			Description: "Ask the runtime about ITSELF and about your own session \u2014 the introspection tool. Ops: self, tools, guide, doc, permissions, agents, lineage, evaluations, channels, help, time, compact, state, capabilities, can, reach, wait, context_items, evict. Start with capabilities to learn what this deployment supports before calling something that would refuse; tools lists what YOU may call and doc returns one tool's full schema. can answers whether your access rules allow an action on a resource (one question or up to 32) before you try it; reach lists the allow and deny patterns your rules hold for one resource type; wait, context_items and evict work only inside an agent run and are refused here; self's identity block names your user, groups and the access lists that apply. Every listing is confined to your own grant \u2014 it reports what you hold, not the deployment's whole catalogue. Do NOT use it to change anything except op=compact, which acts on your own run; the rest are reads. Do NOT use op=agents to discover what you can spawn \u2014 list_agents is the runnable inventory; op=agents is definition metadata.",
			InputSchema: builtinSchema("context"),
		},

		// --- Pause/Resume (v0.8.17 primitives, exposed via Connector in v0.8.18) ---
		{
			Name:        "pause_runtime",
			Description: "Quiesce the whole runtime: stop admitting new work and bring in-flight runs to a stop at a safe point. ADMIN ONLY: this is runtime-global with no tenant dimension, so a tenant or user token will not see it. Nothing in flight is cancelled: each run finishes the model or tool call it is in and parks at its next step; the call waits up to timeout_ms (default 30s) for runs to park and names any that did not (they park at their next step regardless). force_cancelled_count is always 0. While paused, new runs are refused with 503 on every entry surface. Returns {status, duration_ms, force_cancelled_count, paused_runs_count, warnings?}; already pausing or paused is a 409, not a no-op. Use it before a snapshot or a restart, so state is captured at rest. Do NOT use it to stop ONE run \u2014 that is cancel_run; this stops the deployment. It does not lift by itself: the runtime stays paused until resume_runtime.",
			InputSchema: rawJSON(`{
				"type": "object",
				"properties": {"timeout_ms": {"type": "integer", "default": 30000}}
			}`),
		},
		{
			Name:        "resume_runtime",
			Description: "Release a quiesce: every run paused by pause_runtime flips back to running and its loop re-enters. ADMIN ONLY: this is runtime-global with no tenant dimension, so a tenant or user token will not see it. Returns {status, resumed_run_count, warnings?}; calling it when the runtime is not paused is a 409. Use it after the maintenance the pause was covering. Do NOT expect it to revive runs that were FORCE-CANCELLED during the pause \u2014 those ended, and only the parked ones come back. It does not restart the process; it lifts the gate.",
			InputSchema: rawJSON(`{"type": "object"}`),
		},
		{
			Name:        "get_runtime_state",
			Description: "Report whether the runtime is running, pausing or paused, with the number of paused runs and stored snapshots. ADMIN ONLY: this is runtime-global with no tenant dimension, so a tenant or user token will not see it. Returns {status: 'running'|'pausing'|'paused', paused_run_count, snapshots_count}. No arguments, and it changes nothing. Use it to check before pausing, or to poll while a pause drains \u2014 'pausing' means in-flight work has not settled yet. Do NOT use it to list the paused runs themselves \u2014 it returns a count; list_runs enumerates them. Do NOT use it as a health check: it reports the quiesce gate, not whether the deployment is well.",
			InputSchema: rawJSON(`{"type": "object"}`),
		},
		{
			Name:        "resolve_probe",
			Description: "Re-probe every configured model provider NOW and return the refreshed availability matrix: {generated_at, providers: {<id>: {excluded, reachable, models, last_check, last_error}}}. ADMIN ONLY: this is runtime-global with no tenant dimension, so a tenant or user token will not see it. The escape hatch for when a transient outage has left every provider marked unavailable and runs are failing to route. Use it to force a re-check instead of waiting for the next scheduled probe. Do NOT use it as a routine health poll \u2014 it makes a live call to every provider, so it costs something each time. It reports what the resolver can reach; it does not change routing policy or re-enable a provider the operator disabled.",
			InputSchema: rawJSON(`{"type": "object"}`),
		},

		// --- Snapshot (v0.8.17 primitives, exposed via Connector in v0.8.18) ---
		{
			Name:        "create_snapshot",
			Description: "Capture the runtime's state into one versioned JSON envelope: users and token budgets, every definition kind and its active version, memory (incl. unconsolidated items and SQL memory), channels, evaluations, the Path tree, paused runs, and optionally interaction history. Takes the optional section toggles; returns a descriptor (id, created_at, section versions), NOT the envelope itself \u2014 fetch that with get_snapshot or export_snapshot. The descriptor's `warnings` name, by location only, every literal-looking credential in a captured definition (headers, URLs, stdio env/command/args) and every paused run parked on a pending interrupt. A literal travels in the snapshot as written, so replace it with a $cred: or ${LOOMCYCLE_*} reference; in a stdio server's env, command or args only a ${LOOMCYCLE_*} reference resolves. A pending interrupt does not travel: resolve or cancel it, then capture again. ADMIN ONLY: snapshots span every tenant, so there is no confined form of this tool and a tenant or user token will not see it. Use it before a risky migration or to move state to another instance. Do NOT treat it as a backup of everything: per-run secrets and call-time overrides are deliberately excluded and are re-derived from the agent definition on restore. It captures state, not traffic \u2014 a run in flight is captured only if it is PARKED.",
			InputSchema: rawJSON(`{
				"type": "object",
				"properties": {
					"include_history": {"type": "boolean"},
					"since_ts":        {"type": "string", "format": "date-time"},
					"description":     {"type": "string"},
					"max_bytes":       {"type": "integer"}
				}
			}`),
		},
		{
			Name:        "list_snapshots",
			Description: "List captured snapshots, most recent first, capped at 200. Returns metadata only \u2014 id, timestamps, section versions \u2014 never envelope content. ADMIN ONLY: snapshots span every tenant, so there is no confined form of this tool and a tenant or user token will not see it. Use it to find the id you want. Do NOT use it to inspect what a snapshot CONTAINS: fetch the envelope with get_snapshot, or the raw bytes with export_snapshot. There is no paging past 200; older snapshots are only reachable by id.",
			InputSchema: rawJSON(`{"type": "object"}`),
		},
		{
			Name:        "get_snapshot",
			Description: "Fetch ONE snapshot envelope, including its full JSON content, by id. ADMIN ONLY: snapshots span every tenant, so there is no confined form of this tool and a tenant or user token will not see it. Use this when you or an agent needs to READ what a snapshot holds \u2014 inspect it, diff it, decide whether to restore it. Do NOT confuse it with export_snapshot, which returns the same envelope as canonical BYTES for writing to a file or piping to another instance; get_snapshot is the one to parse, export_snapshot is the one to move. An unknown id is an error, not an empty result.",
			InputSchema: rawJSON(`{
				"type": "object",
				"required": ["snapshot_id"],
				"properties": {"snapshot_id": {"type": "string"}}
			}`),
		},
		{
			Name:        "export_snapshot",
			Description: "Return a snapshot's canonical envelope BYTES for one id \u2014 the exact serialization to hand to another instance. ADMIN ONLY: snapshots span every tenant, so there is no confined form of this tool and a tenant or user token will not see it. Use this to move state between deployments: export here, then restore_snapshot with the bytes as raw_json there. Do NOT use it when you want to read or reason about the contents \u2014 get_snapshot returns the same envelope as parsed JSON. Over HTTP the equivalent route streams the body directly, so very large exports need not pass through a tool result. An unknown id is an error, not an empty result.",
			InputSchema: rawJSON(`{
				"type": "object",
				"required": ["snapshot_id"],
				"properties": {"snapshot_id": {"type": "string"}}
			}`),
		},
		{
			Name:        "restore_snapshot",
			Description: "Write a snapshot's state back into this runtime, from a local `snapshot_id` OR from cross-instance `raw_json` bytes. ADMIN ONLY: snapshots span every tenant, so there is no confined form of this tool and a tenant or user token will not see it. Idempotent per row (existing rows are left alone), and the returned counters report what was ACTUALLY written, not what was in the envelope \u2014 a second restore of the same snapshot legitimately reports zeros. `restored` carries every counter by name, including the definition kinds the typed counters omit; restored MCP server definitions are usable at once, on the instance that ran the restore. Restored paused runs are resumed on this instance and continue from where they stopped; paused_runs_resumed counts them, and a run that cannot resume (its agent no longer exists here) is marked failed and named in warnings. Paused runs reference sessions, so a missing session row is synthesized and counted separately as synthesized_sessions. Use snapshot_id for same-instance rollback and raw_json for a migration from another deployment. Do NOT expect it to remove anything: it only adds and fills gaps, so restoring an older snapshot does NOT roll back rows created since. SQL Memory (documents' structure included) is restored one scope at a time, whole or not at all: a scope that already holds rows and lacks some of the snapshot's is left as it is, counted in `restored.sqlmem_scopes_skipped`, and listed in `sqlmem_skipped` with the reason and the tables in the way. A scope an error stopped is counted in `restored.sqlmem_scopes_failed` and listed there too; only the reason `partly_written` means something was written. An envelope whose section version is newer than this runtime understands is refused rather than partially applied.",
			InputSchema: rawJSON(`{
				"type": "object",
				"oneOf": [
					{"required": ["snapshot_id"]},
					{"required": ["raw_json"]}
				],
				"properties": {
					"snapshot_id":     {"type": "string"},
					"raw_json":        {"type": "object", "description": "Inline JSON envelope — pass the same JSON object you'd get from get_snapshot.json_content. Per v0.8.18, raw_json is a JSON object on the MCP wire (not a base64 string), so export_snapshot.raw_json → restore_snapshot.raw_json round-trips natively."},
					"include_history": {"type": "boolean"}
				}
			}`),
		},
		{
			Name:        "delete_snapshot",
			Description: "Delete one snapshot by id. Idempotent \u2014 it succeeds whether or not the row existed, so a repeat call is not an error. ADMIN ONLY: snapshots span every tenant, so there is no confined form of this tool and a tenant or user token will not see it. Use it to prune old captures. Do NOT expect it to touch runtime state: it removes the stored envelope only, and anything already restored from it stays exactly as it is. There is no undo, and no separate archive \u2014 export_snapshot first if the bytes still matter.",
			InputSchema: rawJSON(`{
				"type": "object",
				"required": ["snapshot_id"],
				"properties": {"snapshot_id": {"type": "string"}}
			}`),
		},
		// --- Interruption (v0.8.16) — the 21st meta-tool ---
		{
			Name:        "interruption_resolve",
			Description: "Resolve a pending Interruption.ask from outside the agent loop. Lets an external orchestrator (Claude Code, custom dashboard) act as the human answerer when the operator yaml configures `interruption.backend: mcp_server:...` or when the orchestrator wants to take over the webui default. Send `answer`, or for a team walk's pause `action`. Writes the answer, wakes the blocked agent loop, publishes _system/interrupts/resolved for downstream consumers. Returns 409-equivalent error on already-resolved / timed-out / cancelled rows. Use it when an agent is BLOCKED waiting on a human answer and you are acting as that human. Do NOT use it to message a running agent that is not asking anything \u2014 there is nothing to resolve, and a run that merely takes input is a session continuation via spawn_run. Do NOT use it to stop a run: answering releases the agent to carry on, and cancel_run is what ends it.",
			InputSchema: rawJSON(interruptionResolveSchema),
		},
		// v0.9.x n8n RFC Phase 0 — channel listing + run-state streaming.
		{
			Name:        "list_channels",
			Description: "List every operator-declared channel with aggregate traffic stats across ALL scopes \u2014 message_count, oldest_visible_at, newest_visible_at. No arguments. ADMIN ONLY: it aggregates over every user's scope, so it has no tenant-confined form and a tenant or user token will not see this tool at all. Use it to answer \"what channels exist and is anything backing up\". Do NOT use it to read messages \u2014 it returns counts and timestamps, never payloads; use subscribe_channel or peek_channel for those. If you hold a tenant token, use `channel` op=list_channels instead: same listing, confined to what you may see.",
			InputSchema: rawJSON(`{"type": "object"}`),
		},
		{
			Name:        "stream_user_run_states",
			Description: "Subscribe to run state transitions for one user_id. Returns {events: [RunStateEvent...], count}. When the session opted into capabilities.loomcycle.runEvents=true, each matching event also arrives as a notifications/loomcycle/run_state notification and the response carries an empty events array (count only). Filters: statuses (e.g. ['completed','failed']), agent (exact name), and walk_id \u2014 one team walk: the walk's own run and the runs it spawned (matched on parent_context.walk_id). parent_run_id narrows to one run's direct children instead (matched on each event's parent_run_id; the run's own transitions are not included). A team walk's own run_id IS its walk_id, so filtering by the id a detached run returned gives a live view of that workflow: the walk starting, pausing and ending, and its agents. max_events caps the response at N events; timeout_ms bounds the blocking wait. A run that starts waiting while running \u2014 held for a review verdict, parked for the operator's next message, blocked on a channel subscribe or an interruption ask, or waiting for its background children \u2014 emits a status=running event carrying awaited_state (review, input, channel, interrupted or children), awaited_on (the channel, the interruption kind, the hook holding a review, or the child run ids) and, for a review with a deadline, hold_expires_at; when the wait ends it emits status=running with no awaited_state. A sub-agent's events carry parent_run_id, the run that spawned it (absent for a top-level run); build a run tree from parent_run_id, not parent_agent_id, which every run of an agent reuses. Use it to WATCH runs as they change \u2014 a dashboard, or a live view of one team walk's agents. Do NOT use it to fetch the state of a run you already hold a handle for: get_run answers that in one call without a subscription. Do NOT expect run OUTPUT here \u2014 these are state transitions, never final text or transcripts.",
			InputSchema: rawJSON(`{
				"type": "object",
				"required": ["user_id"],
				"properties": {
					"user_id":    {"type": "string"},
					"statuses":   {"type": "array", "items": {"type": "string"}},
					"agent":      {"type": "string"},
					"walk_id":    {"type": "string", "description": "Only this team walk (its run_id): the walk's own run and the runs it spawned."},
					"parent_run_id": {"type": "string", "description": "Only this run's direct children: the runs whose parent_run_id is this run_id. Not the run itself."},
					"labels":     {"type": "object", "additionalProperties": {"type": "string"}, "maxProperties": 8, "description": "Only the runs of team walks that carry every one of these labels, each with exactly that value."},
					"max_events": {"type": "integer", "minimum": 1, "default": 16},
					"timeout_ms": {"type": "integer", "minimum": 100, "default": 30000}
				}
			}`),
		},
		// v0.9.x Channel CRUD — admin + per-user publish / subscribe /
		// peek / ack. Mirrors the HTTP routes; scope + scope_id select
		// the cursor namespace.
		{
			Name:        "publish_channel",
			Description: "Put ONE message on an operator-declared channel. Takes `channel`, `scope` ('global' or 'user'), `scope_id` (REQUIRED when scope='user', ignored when 'global'), `payload` (any JSON value), and optional `deliver_at` (RFC3339Nano) to defer delivery \u2014 subscribers wake at visible_at, not before. Returns {msg_id, channel, created_at, visible_at?, subject_known?}; subject_known:false means no such user is on record, and the message is stored anyway. This is the single-op twin of `channel` op=publish; use whichever fits, but reach for `channel` if you also need await, broadcast or release, which exist only there. Do NOT use it to send one payload to SEVERAL channels \u2014 that is `channel` op=broadcast, which pre-flights permissions across all of them atomically instead of leaving you half-published. The channel must already be declared by the operator; publishing to an unknown name is refused rather than creating it.",
			InputSchema: rawJSON(`{
				"type": "object",
				"required": ["channel", "scope", "payload"],
				"properties": {
					"channel":    {"type": "string"},
					"scope":      {"type": "string", "enum": ["global", "tenant", "user"]},
					"scope_id":   {"type": "string", "description": "REQUIRED when scope=user (must be the user_id); ignored when scope=global."},
					"payload":    {},
					"deliver_at": {"type": "string"}
				}
			}`),
		},
		{
			Name:        "subscribe_channel",
			Description: "Read the next batch of messages and COMMIT the cursor in one step \u2014 at-most-once delivery. Takes `channel`, `scope`, `scope_id` (REQUIRED when scope='user') and optional `wait_ms`: it returns immediately when messages are waiting, otherwise long-polls up to wait_ms (capped by the operator's limit). Returns {channel, messages:[{id, value, published_at}...], next_cursor}. The cursor advances as soon as the batch is returned, so a message you fail to process is GONE \u2014 this is the right choice when losing one is cheaper than handling it twice. Do NOT use it when processing must survive a crash: use peek_channel to read, do the durable work, then ack_channel to commit \u2014 that is at-least-once, and the pair exists for exactly this. An empty batch after wait_ms is a normal result, not an error.",
			InputSchema: rawJSON(`{
				"type": "object",
				"required": ["channel", "scope"],
				"properties": {
					"channel":      {"type": "string"},
					"scope":        {"type": "string", "enum": ["global", "tenant", "user"]},
					"scope_id":     {"type": "string", "description": "REQUIRED when scope=user (must be the user_id); ignored when scope=global."},
					"from_cursor":  {"type": "string"},
					"max_messages": {"type": "integer", "minimum": 1, "maximum": 100, "default": 10},
					"wait_ms":      {"type": "integer", "minimum": 0, "default": 0}
				}
			}`),
		},
		{
			Name:        "peek_channel",
			Description: "Read messages WITHOUT committing the cursor \u2014 the read half of at-least-once processing. Takes `channel`, `scope`, `scope_id` (REQUIRED when scope='user'). Returns {channel, messages:[...]}. Nothing is consumed: the same messages come back on the next peek until you advance the cursor with ack_channel. USE THIS with ack_channel when a message must not be lost \u2014 peek, do the durable work, then ack. Do NOT use it alone as a polling loop: without an ack you will re-read the same messages forever. Do NOT use it when at-most-once is fine \u2014 subscribe_channel does the read and the commit in one round trip.",
			InputSchema: rawJSON(`{
				"type": "object",
				"required": ["channel", "scope"],
				"properties": {
					"channel":      {"type": "string"},
					"scope":        {"type": "string", "enum": ["global", "tenant", "user"]},
					"scope_id":     {"type": "string", "description": "REQUIRED when scope=user (must be the user_id); ignored when scope=global."},
					"from_cursor":  {"type": "string"},
					"max_messages": {"type": "integer", "minimum": 1, "maximum": 100, "default": 10}
				}
			}`),
		},
		{
			Name:        "list_team_channels",
			Description: "List the channels a TEAM declares for itself, with each one's definition and traffic counts. Takes `team` (the team's name). Returns {team, channels:[{name, scope, semantic, hold, default_ttl, max_messages, declared_in, def_id, version, message_count, held_count, awaiting_hooks_count, oldest_visible_at, newest_visible_at}]}. A team's own channels are written and read only from inside the team, so list_channels never shows them and peek_channel refuses them; this is how the person who runs the team sees them. `declared_in` says which version the definition was read from: active, inactive (a stored version that is not the active one) or retired. Counts are the channel's in the team's tenant; for a user-scoped channel they are summed over every user. An unknown team, or one in another tenant, is not found. Read-only. USE THIS to see whether a team's channel holds anything before debugging a walk that waits on it. Do NOT use it for an operator-declared channel: that is list_channels.",
			InputSchema: rawJSON(`{
				"type": "object",
				"required": ["team"],
				"properties": {
					"team":   {"type": "string", "description": "The team's name."},
					"tenant": {"type": "string", "description": "Only for a caller who sees every tenant: the tenant that holds the team. Anyone else reads their own tenant's team and omits it."}
				}
			}`),
		},
		{
			Name:        "peek_team_channel",
			Description: "Read messages on one of a TEAM's own channels WITHOUT advancing any cursor. Takes `team` and `name` (the channel's name inside the team, without the leading ./). Returns {team, name, scope, declared_in, messages:[{id, value, published_at}]}. Nothing is consumed: the team still reads every message, and the same ones come back on the next call. Held messages are not listed; list_team_channels counts them. A user-scoped channel is read at your own user; `user_id` reads another user's and is honoured only for a caller who may read any user's channel. A name the team does not declare answers that the team declares no such channel. USE THIS to check what a state, a schedule or a webhook wrote into a team's channel. Do NOT pass the stored name or ./name to peek_channel: it refuses both. There is no ack, publish or purge for a team's own channel from outside the team.",
			InputSchema: rawJSON(`{
				"type": "object",
				"required": ["team", "name"],
				"properties": {
					"team":         {"type": "string", "description": "The team's name."},
					"name":         {"type": "string", "description": "The channel's name inside the team, e.g. journal for ./journal."},
					"user_id":      {"type": "string", "description": "For a user-scoped channel: whose messages to read. Default: your own."},
					"from_cursor":  {"type": "string"},
					"max_messages": {"type": "integer", "minimum": 1, "maximum": 100, "default": 10},
					"tenant":       {"type": "string", "description": "Only for a caller who sees every tenant: the tenant that holds the team."}
				}
			}`),
		},
		{
			Name:        "release_team_channel",
			Description: "Deliver HELD messages on one of a TEAM's own channels to the team's readers. Takes `team` and `name` (the channel's name inside the team, without the leading ./), and optionally `count` (how many, oldest first; default 1, at most 1000). Returns {team, name, released:[message ids], released_count, still_held}. A channel a team declares with hold: true stores every publish and delivers none until released; this is the operator's side of that breakpoint, so a team whose own states, schedule or webhook write to a held channel can be stepped one message at a time. It delivers only what the team itself wrote: there is no publish, ack or purge for a team's own channel from outside the team. Releasing when nothing is held is not an error and reports zero. A user-scoped channel is released at your own user; `user_id` names another's and is honoured only for a caller who may act on any user's channel. USE list_team_channels first to see held_count. Do NOT use it on an operator-declared channel: that is the channel's own release.",
			InputSchema: rawJSON(`{
				"type": "object",
				"required": ["team", "name"],
				"properties": {
					"team":    {"type": "string", "description": "The team's name."},
					"name":    {"type": "string", "description": "The channel's name inside the team, e.g. inbox for ./inbox."},
					"count":   {"type": "integer", "minimum": 1, "maximum": 1000, "default": 1, "description": "How many held messages to deliver, oldest first."},
					"user_id": {"type": "string", "description": "For a user-scoped channel: whose held messages to deliver. Default: your own."},
					"tenant":  {"type": "string", "description": "Only for a caller who sees every tenant: the tenant that holds the team."}
				}
			}`),
		},
		{
			Name:        "ack_channel",
			Description: "Commit the cursor for a (channel, scope, scope_id) tuple \u2014 the second half of at-least-once processing. Takes `channel`, `scope`, `scope_id` (REQUIRED when scope='user') and the `cursor` you are acknowledging. Returns {ok: true}. Cursors move FORWARD only: an older cursor is refused with channel_cursor_regression rather than silently rewinding, so a late ack cannot replay messages someone else has moved past. USE THIS after peek_channel, once the work is durable. Do NOT use it after subscribe_channel \u2014 that already committed. There is no un-ack: to re-process a message, republish it.",
			InputSchema: rawJSON(`{
				"type": "object",
				"required": ["channel", "scope", "cursor"],
				"properties": {
					"channel":  {"type": "string"},
					"scope":    {"type": "string", "enum": ["global", "tenant", "user"]},
					"scope_id": {"type": "string", "description": "REQUIRED when scope=user (must be the user_id); ignored when scope=global."},
					"cursor":   {"type": "string"}
				}
			}`),
		},
	}
}

func rawJSON(s string) json.RawMessage { return json.RawMessage(s) }

// MetaToolCount is the number of meta-tools the LoomCycle MCP server exposes.
// The CLI help (internal/cli) prints this so the advertised count is sourced
// from the registry and can never drift — the static "33" in the help text
// went stale once the registry had grown to 40.
func MetaToolCount() int { return len(toolDescriptors()) }

// decisionDescription is the `decision` tool's description: the Decision
// builtin's own, so the two cannot drift, with the help pointer rewritten for
// this transport (the help is served by the `context` tool here), and what a
// caller with no run needs to know: who pays, and the neighbour it would
// otherwise reach for.
func decisionDescription() string {
	desc := (&builtin.Decision{}).Description()
	desc = strings.Replace(desc, "Context op=help topic=Decision", "call the `context` tool with {\"op\": \"help\", \"topic\": \"Decision\"}", 1)
	return desc + " The call's tokens are charged to you, the calling principal, and count against your token budget: a caller at a hard budget is refused before any model is asked." +
		" Do NOT use spawn_run for a judgement this tool can make: a run costs a model's whole reply, this costs a few tokens." +
		" The models are the ones this deployment's operator listed; a deployment that lists none answers every call with decision_not_configured."
}

// builtinSchema returns the canonical input schema for an op-dispatched
// builtin wrapper (memory, channel, agentdef, …), sourced from the
// builtin tool itself so the advertised MCP schema can't drift from the
// tool's real validation. Falls back to a bare object if the wrapper has
// no registered schema — a programmer error caught by
// TestBuiltinWrapperSchemas_CoverAllWrappers.
func builtinSchema(name string) json.RawMessage {
	if s, ok := builtin.MCPWrapperInputSchema(name); ok {
		return s
	}
	return rawJSON(`{"type": "object"}`)
}

// interruptionResolveSchema is interruption_resolve's input: an answer, or a
// typed action for a team walk's pause. Neither is a missing answer, which the
// resolve refuses.
const interruptionResolveSchema = `{
	"type": "object",
	"required": ["run_id", "interrupt_id"],
	"properties": {
		"run_id":       {"type": "string", "description": "The run that owns the pending interrupt."},
		"interrupt_id": {"type": "string", "description": "The intr_... id surfaced via _system/interrupts/pending or EventInterruptionPending."},
		"kind":         {"type": "string", "enum": ["question"], "description": "Discriminator. v0.8.16 supports only 'question'. Optional; defaults to 'question'."},
		"answer":       {"type": "string", "description": "The human's answer. When the original ask declared options, MUST be one of them (server-side validated) \u2014 unless the interrupt allows other answers (allow_other), when any non-empty answer of at most 4000 characters is accepted."},
		"action":       {"type": "string", "enum": ["continue", "release", "reroute", "abort"], "description": "A typed answer to a team walk's pause (an interrupt with walk_pause), in place of answer. Must be one of walk_pause.answers. One that is incomplete or not offered is refused and the walk stays paused, where an unrecognised answer text aborts it."},
		"count":        {"type": "integer", "minimum": 1, "description": "With action release: how many of the pending runs to dispatch."},
		"state":        {"type": "string", "description": "With action reroute: the state to go to, one of walk_pause.reroute_to."},
		"resolved_by":  {"type": "string", "description": "Audit attribution for who resolved it (free-form). Defaults to 'mcp' when surfaced via this tool."}
	}
}`
