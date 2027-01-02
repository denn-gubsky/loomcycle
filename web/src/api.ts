// Thin client over loomcycle's /v1/* surface. Auth is via the HttpOnly Web UI
// session cookie the server sets at sign-in — fetch() includes it automatically
// because we're same-origin, and lib/uiSession adds the X-Loomcycle-UI header
// the server's CSRF check asks for. No bearer header needed.
//
// Every failed response is thrown through apiError (lib/apiError), so an
// access-control refusal (403 acl_denied / insufficient_scope /
// acl_self_elevation) renders the same readable message on every page.

import { ApiError, apiError } from "./lib/apiError";
import type { AclCatalog, EvaluationRequest, Rule } from "./lib/aclRules";
import type { OntologyPlanResult } from "./lib/ontologyRetirePlan";
import type { OntologyPlanChange } from "./lib/ontologyProposedChange";

export interface UserSummary {
  user_id: string;
  running_count: number;
  total_count: number;
  last_started_at: string;
  // RFC BX P2a — first-class users-table fields merged over the run-derived
  // activity above. `registered` distinguishes a managed user row (true) from a
  // subject seen only in runs (false); the record fields are empty for the
  // latter. Optional so older servers (which omit them) still typecheck.
  registered?: boolean;
  display_name?: string;
  access_mode?: string; // "tenant" | "isolated"
  status?: string; // "active" | "disabled"
  // Set when a subject erasure made the user a tombstone: it cannot be
  // re-enabled, edited or deleted (the server answers 409 user_erased).
  erased_at?: string;
}

export interface ListUsersResponse {
  users: UserSummary[];
}

// tenant is the super-admin tenant-focus (?tenant=); a tenant principal's
// own tenant is enforced server-side regardless, so this is admin-only in
// practice and harmless when set by a tenant (ignored by the backend).
export function listUsers(tenant?: string): Promise<ListUsersResponse> {
  const q = tenant ? `?tenant=${encodeURIComponent(tenant)}` : "";
  return jsonFetch<ListUsersResponse>(`/v1/_users${q}`);
}

// TenantSummary is one row of GET /v1/_tenants: a tenant with activity, and how
// much. Derived from runs server-side, so a tenant that has never started a run
// is absent — the list is "tenants seen", not "tenants that exist".
export interface TenantSummary {
  tenant: string;
  users: number;
  runs: number;
}

export interface ListTenantsResponse {
  tenants: TenantSummary[] | null;
}

// ADMIN ONLY: the list of tenants is itself cross-tenant information, so a
// tenant-confined principal gets a 403 here rather than a filtered list.
export function listTenants(): Promise<ListTenantsResponse> {
  return jsonFetch<ListTenantsResponse>("/v1/_tenants");
}

// --- RFC BX Phase 2: tenant-owned users + delegated per-user token minting ---

// UserRecord is one first-class users-table row (POST/PATCH /v1/_users).
// The tenant is server-derived from the principal, never sent.
export interface UserRecord {
  tenant_id: string;
  subject: string;
  display_name: string;
  access_mode: string; // "tenant" | "isolated"
  status: string; // "active" | "disabled"
  created_at: string;
  created_by: string;
  erased_at?: string; // set for an erasure's tombstone
}

export interface CreateUserBody {
  subject: string;
  display_name?: string;
  access_mode?: string; // default "tenant" server-side
  status?: string; // default "active" server-side
}

// tenant: the tenant an admin is managing (the topbar focus). Omitted, the
// server uses the caller's own tenant — right for a tenant operator, wrong for
// an admin looking at another tenant's users.
export function createUser(body: CreateUserBody, tenant?: string): Promise<UserRecord> {
  return jsonFetch<UserRecord>(withTenant("/v1/_users", tenant), {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
}

// updateUser PATCHes mutable fields; an omitted key leaves the column unchanged.
export interface UpdateUserBody {
  display_name?: string;
  access_mode?: string;
  status?: string;
}

export function updateUser(subject: string, body: UpdateUserBody, tenant?: string): Promise<UserRecord> {
  return jsonFetch<UserRecord>(withTenant(`/v1/_users/${encodeURIComponent(subject)}`, tenant), {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
}

// deleteUser removes the identity row (204 No Content). Owned data is left
// intact — deleting the record is not erasure. Raw fetch (empty body).
export function deleteUser(subject: string, tenant?: string): Promise<void> {
  return deletePath(`/v1/_users/${encodeURIComponent(subject)}`, tenant);
}

async function deletePath(path: string, tenant?: string): Promise<void> {
  const resp = await fetch(baseURL + withTenant(path, tenant), {
    method: "DELETE",
    credentials: "same-origin",
  });
  if (!resp.ok) {
    if (redirectToLoginOn401(resp.status)) return;
    const b = await resp.text();
    throw apiError(resp.status, resp.statusText, b);
  }
}

// --- RFC IP: guests — users of another tenant who work in this one ---

// Guest is one membership (GET /v1/_users/guests). The guest is also an
// ordinary row of GET /v1/_users, under the same subject.
export interface Guest {
  tenant_id: string;
  subject: string; // guest:<home_tenant>:<home_subject>
  home_tenant: string;
  home_subject: string;
  display_name: string;
  access_mode: string;
  groups: string[] | null; // direct groups
  expires_at?: string;
  note: string;
  created_at: string;
  created_by: string;
  live: boolean; // false: lapsed and not ended yet
}

export interface AdmitGuestBody {
  home_tenant: string;
  home_subject: string;
  access_mode: string;
  groups?: string[];
  expires_at?: string;
  note?: string;
}

// An omitted key is left as it is; expires_at: null removes the expiry.
export interface UpdateGuestBody {
  groups?: string[];
  expires_at?: string | null;
  note?: string;
}

// listGuests is null where nobody can be a guest: the deployment has guests
// off (or the server predates them), or the tenant is the shared one.
export async function listGuests(tenant?: string): Promise<Guest[] | null> {
  try {
    return (await jsonFetch<{ guests: Guest[] | null }>(withTenant("/v1/_users/guests", tenant))).guests ?? [];
  } catch (e) {
    if (e instanceof ApiError && (e.status === 404 || e.status === 405 || e.code === "tenant_required")) return null;
    throw e;
  }
}

export function admitGuest(body: AdmitGuestBody, tenant?: string): Promise<Guest> {
  return postJSONBody<Guest>("/v1/_users/guests", body, tenant);
}

export function updateGuest(subject: string, body: UpdateGuestBody, tenant?: string): Promise<Guest> {
  return jsonFetch<Guest>(withTenant(`/v1/_users/guests/${encodeURIComponent(subject)}`, tenant), {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
}

// removeGuest ends the membership (204). The user row stays, disabled.
export function removeGuest(subject: string, tenant?: string): Promise<void> {
  return deletePath(`/v1/_users/guests/${encodeURIComponent(subject)}`, tenant);
}

// MyTenant is a tenant the signed-in person may work in: their own, or one
// that admitted them as a guest (GET /v1/_me/tenants).
export interface MyTenant {
  tenant_id: string;
  home: boolean;
  subject: string;
  groups: string[];
  expires_at?: string;
}

// listMyTenants is empty where nobody can be a guest (the deployment has
// guests off, or the server predates them).
export async function listMyTenants(): Promise<MyTenant[]> {
  try {
    return (await jsonFetch<{ tenants: MyTenant[] | null }>("/v1/_me/tenants")).tenants ?? [];
  } catch (e) {
    if (e instanceof ApiError && e.status === 404) return [];
    throw e;
  }
}

// enterTenant moves this browser's session to another of listMyTenants; ""
// goes back to the person's own tenant.
export function enterTenant(tenant: string): Promise<MyTenant> {
  return jsonFetch<MyTenant>("/v1/_me/tenant", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ tenant_id: tenant }),
  });
}

// MintedUserToken is the show-once result of POST /v1/_users/{subject}/tokens.
// `token` is the plaintext, returned exactly once and never retrievable again.
export interface MintedUserToken {
  def_id: string;
  token: string;
  token_suffix: string;
  name: string;
  scopes: string[];
  created_at: string;
  expires_at?: string;
  warning: string;
}

// mintUserToken mints a bearer for a member. Scopes are DERIVED server-side from
// the user's access_mode (not sent) and the tenant is forced from the principal.
export function mintUserToken(subject: string): Promise<MintedUserToken> {
  return jsonFetch<MintedUserToken>(`/v1/_users/${encodeURIComponent(subject)}/tokens`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
  });
}

// UserTokenMeta is one token row from GET /v1/_users/{subject}/tokens —
// METADATA ONLY (no plaintext, no hash). `active` uses the auth validity rule.
export interface UserTokenMeta {
  def_id: string;
  name: string;
  scopes: string[];
  created_at: string;
  retired_at?: string;
  expires_at?: string;
  active: boolean;
}

export interface ListUserTokensResponse {
  subject: string;
  tokens: UserTokenMeta[];
}

export function listUserTokens(subject: string): Promise<ListUserTokensResponse> {
  return jsonFetch<ListUserTokensResponse>(`/v1/_users/${encodeURIComponent(subject)}/tokens`);
}

// revokeUserToken retires one member token (immediate). Returns {def_id,
// retired_at}; a cross-tenant / privileged def_id is an opaque 404.
export function revokeUserToken(subject: string, defID: string): Promise<{ def_id: string; retired_at: string }> {
  return jsonFetch(`/v1/_users/${encodeURIComponent(subject)}/tokens/${encodeURIComponent(defID)}`, {
    method: "DELETE",
  });
}

// HealthResponse mirrors handleHealthz on the server. v0.8.21 added
// build identifiers (version/commit/built/uptime_seconds) so the UI
// topbar can show the real running version, plus metrics_enabled so
// the Activity Monitor can render its "metrics off" empty state on
// mount without probing /v1/_metrics and getting 503. Pre-v0.8.21
// servers return just {"ok":true}; the new fields are undefined on
// those responses, which the UI treats accordingly.
export interface HealthResponse {
  ok: boolean;
  version?: string;
  commit?: string;
  built?: string;
  uptime_seconds?: number;
  metrics_enabled?: boolean;
  // Cluster view (v0.12.0): set only when LOOMCYCLE_REPLICA_ID is.
  replica_id?: string;
  replicas?: HealthReplica[];
  ui_api_level?: number;
  ui_bundle?: { source: string; ui_version?: string; fallback_reason?: string };
  // Conditions an operator should fix; absent when there are none.
  warnings?: string[];
}

// HealthReplica is one row of the replicas table (coord.Replica).
export interface HealthReplica {
  id: string;
  hostname: string;
  started_at: string;
  last_heartbeat_at: string;
  version: string;
}

export function getHealth(): Promise<HealthResponse> {
  // /healthz isn't under /v1/ — it's unauthenticated and lives at
  // the root mux per the server's pattern.
  return jsonFetch<HealthResponse>("/healthz");
}

// ConfigTeamStatus is one team of the server's `teams:` configuration (RFC GS)
// and whether the shared tier holds the version the configuration wrote:
// "conflict" = a team made over the API holds the name, "not_written" = the
// boot refused it (detail says why, on the replica that ran the boot).
export interface ConfigTeamStatus {
  name: string;
  status: "written" | "conflict" | "not_written";
  active_def_id?: string;
  detail?: string;
}

// One series of loomcycle_deprecated_use_total: how many runs on this replica
// had a definition naming a tool or field v1.172.0 removed, since it started.
export interface DeprecatedUseCount {
  kind: string;
  name: string;
  count: number;
}

// What v1.172.0 removed that stored definitions still name (RFC GW P15 Q3;
// the P14 shape kept): config is always empty on a v1.172.0 server, since a
// config naming a removed item does not load; runs is this replica's run
// counts, the only place a stored definition's use shows.
export interface ConfigDeprecations {
  config: string[];
  runs: DeprecatedUseCount[];
}

export interface ConfigTeamsResponse {
  teams: ConfigTeamStatus[];
  reconciled_at?: string; // when this replica wrote the teams; absent on another replica
  reconcile_error?: string;
  deprecations?: ConfigDeprecations; // absent from an older server
}

// getConfigTeams reads GET /v1/_config/teams (admin).
export function getConfigTeams(): Promise<ConfigTeamsResponse> {
  return jsonFetch<ConfigTeamsResponse>("/v1/_config/teams");
}

// StoredCode is one definition whose code no operator is known to have written.
export interface StoredCode {
  tenant_id: string;
  family: string; // agent | team | hook
  name: string;
  version: number;
  def_id: string;
  author: string; // tenant_operator | member | run | unknown
}

// CodeAuthoring mirrors codeAuthoringResponse (internal/api/http/code_author.go):
// who may store new code on this deployment, and the code no operator vouched for.
export interface CodeAuthoring {
  value: "admin" | "tenant" | "member";
  explicit: boolean; // the operator set LOOMCYCLE_CODEJS_AUTHORING
  reason: string;
  open_for_several: boolean;
  definitions: { total: number; unvouched: StoredCode[] };
}

// getCodeAuthoring reads GET /v1/_code_authoring (admin).
export function getCodeAuthoring(): Promise<CodeAuthoring> {
  return jsonFetch<CodeAuthoring>("/v1/_code_authoring");
}

// Agent mirrors agentResponse on the server (internal/api/http/server.go).
// Field names use snake_case to match the wire shape; renaming any of
// them is a wire change, not a UI change.
export interface Agent {
  agent_id: string;
  run_id: string;
  session_id: string;
  // agent is the YAML-declared agent name ("qa-agent",
  // "company-researcher") — what the operator wants to see in lists.
  // Empty when loomcycle's parser didn't see a session row (legacy
  // rows pre-dating the agent column on the JOIN).
  agent: string;
  parent_agent_id: string | null;
  // The run that spawned this one; absent for a top-level run. Unlike
  // parent_agent_id, which every run of an agent reuses, it names one run.
  parent_run_id?: string;
  user_id: string;
  // "configured" = created but not started (a draft; see createConfiguredRun).
  // "rejected" = a reviewer turned the held answer down without feedback.
  // "queued" = accepted, waiting for a run slot (queue_position / queue_reason).
  status: "configured" | "queued" | "running" | "completed" | "failed" | "cancelled" | "rejected";
  started_at: string;
  completed_at: string | null;
  stop_reason: string | null;
  // "none" for a no-trace run: nothing it said was stored.
  retention?: string;
  // The OpenTelemetry trace the run was recorded in; absent when tracing was
  // off or the trace not sampled.
  trace_id?: string;
  error: string | null;
  usage: {
    input_tokens?: number;
    output_tokens?: number;
    cache_creation_tokens?: number;
    cache_read_tokens?: number;
    model?: string;
    // The provider that served the run's final successful iteration — differs
    // from the configured one after a runtime fallback.
    provider?: string;
  };
  last_heartbeat_at: string | null;
  live: boolean;
  // interactive marks a persistent interactive run (parks at end_turn for
  // operator steering). Drives the run page's interactive-session switcher
  // and the runs-page "interactive" tag. Absent/false for ordinary runs.
  interactive?: boolean;
  // v0.8.21 awaited-state surface. Empty/absent for non-running
  // runs AND for running runs making normal progress. When set,
  // `awaited_state` is "channel" (open Channel.subscribe, or a long-polling
  // Channel.await — `awaited_on` then lists its channels comma-separated),
  // "interrupted" (open Interruption.ask), "review" (held for an
  // operator's verdict), "input" (an interactive run parked for the
  // operator's next turn) or "children" (it ended its turn and waits for its
  // background children), and `awaited_on` carries the channel name,
  // interruption kind, the agent_stop hook holding a review or the child run
  // ids (", "-separated, bounded with ", +N more").
  awaited_state?: "channel" | "interrupted" | "review" | "input" | "children" | "";
  awaited_on?: string;
  // Where a "queued" run stands now: 1 is the next to start; the reason is
  // its user's run cap ("user_cap"), its tenant's ("tenant_cap") or every slot
  // taken ("global_cap"). "walk_limit" is a team walk whose walk group is full.
  // Single-run read only, from the replica holding the run's wait; a walk waiting
  // for its group has both from every replica.
  queue_position?: number;
  queue_reason?: "user_cap" | "tenant_cap" | "global_cap" | "walk_limit";
  // draft is a CONFIGURED run's request as it will start, in the server's
  // snake_case wire keys — what updateConfiguredRun edits. Present only while
  // the run is configured; it never holds a secret.
  draft?: Record<string, unknown>;
  // result is the run's answer and spec its merged configuration record.
  // Single-run read only (getAgent / GET /v1/runs/{run_id}); list rows omit
  // both.
  result?: {
    final_text?: string;
    state?: Record<string, unknown>;
    structured?: Record<string, unknown>;
  };
  spec?: Record<string, unknown>;
  // parent_context is the caller-tracking lineage the run carries (inherited
  // from its root by sub-agents). Omitted when the run carried none.
  parent_context?: RunParentContext;
  // v0.12.x cluster mode: the replica owning this run's live cancel
  // handle. Absent in single-replica deployments (the server omits
  // the field when its replica_id is unset).
  replica_id?: string;
  // RFC BK P3: this run is a LIVE resident interactive sub-agent (opened via
  // Agent op=open). `resident_state` is its current state — "running" (mid-turn)
  // or "awaiting_input" (parked). Absent for ordinary runs.
  resident?: boolean;
  resident_state?: "running" | "awaiting_input" | "completed" | "failed" | "";
}

// RunParentContext mirrors the server's store.ParentContext.
export interface RunParentContext {
  root_agent_run_id?: string;
  function_key?: string;
  tier_at_run?: string;
  board_scope?: string;
  board_chunk_id?: string;
  board_document_id?: string;
  walk_id?: string;
  wave_id?: string;
  wave_index?: number;
  state?: string;
  state_visit?: number;
}

export interface ListAgentsResponse {
  agents: Agent[];
}

// ResidentChild mirrors the server's residentInfo (RFC BK P3) — a live resident
// interactive sub-agent, from GET /v1/_resident.
export interface ResidentChild {
  child_run_id: string;
  agent_id: string;
  agent?: string;
  parent_agent_id?: string;
  tenant_id?: string;
  state: "running" | "awaiting_input" | "completed" | "failed";
  idle_ttl_seconds: number;
  last_used_at: string;
}

// LimitEventInfo mirrors providers.LimitInfo — the sidecar on a `limit`
// event (RFC AW per-scope token budgets). The event is SERVER-generated
// (not from a provider): emitted once per (scope, severity) per run when a
// scope crosses its soft/hard ceiling. Present identically on the live SSE
// `limit` frame and the persisted `limit` transcript row, so the terminal
// renders both through the same path. Non-secret (ids + integer counts).
//
// RFC IO adds scope "app_binding": a workspace program's model budget on one
// binding, scope_id "<workspace_id>#<binding>", window "binding", sent once
// as a soft warning at 80% of the grant's model_budget.
export interface LimitEventInfo {
  scope: string; // operator | tenant | user | app_binding
  scope_id?: string; // tenant id / user subject / <workspace_id>#<binding>; "" for operator-global
  severity: "soft" | "hard" | string; // soft = warn, hard = next run refused
  window: string; // "month" (calendar month, UTC); "binding" for app_binding
  used: number; // month-to-date token total at the crossing
  limit: number; // the tier crossed (the soft or hard ceiling)
  message?: string;
}

// AppCallEventInfo mirrors providers.AppCallInfo — the sidecar on an
// `app_call` event: one call a workspace program made through its run (RFC
// IO). Never the program's address; input and result cut and masked as a
// tool call's are, and absent in a run that stores no content.
export interface AppCallEventInfo {
  workspace_id: string;
  workspace?: string; // the workspace's name in its run
  binding: number; // the binding's generation
  seq?: number; // the call's number on its binding; absent when refused before it
  tool: string; // "" on a summary record
  op?: string; // the grant name(s) the call needed
  outcome: "ok" | "error" | "refused" | "unrecorded" | string;
  code?: string; // the named refusal, or app_call_failed
  duration_ms: number;
  request_bytes: number;
  result_bytes: number;
  input?: string;
  result?: string;
  // Only on a summary record (outcome "unrecorded"): the calls over the
  // binding's record cap, counted by tool, op, outcome and code.
  unrecorded?: AppCallCountInfo[];
}

export interface AppCallCountInfo {
  tool: string;
  op?: string;
  outcome: string;
  code?: string;
  count: number;
}

// FileCapturedEventInfo mirrors providers.FileCapturedInfo — the sidecar on a
// `file_captured` event: a file a tool returned, kept in the run's inbox
// volume instead of reaching the model. Never the bytes, never a URL's query.
export interface FileCapturedEventInfo {
  ref: string; // volume:inbox:<dir>/<name>
  media_type: string;
  size: number; // bytes
  sha256: string;
  origin: string; // mcp:<server>/<tool> | http | webfetch | download:<host> | extract:…
  run_id?: string; // the run whose tool returned it (a sub-agent's, on the tree's stream)
  // The `file_stored` event (RFC HS) carries the same sidecar for a file the
  // File tool wrote into a named volume; origin is empty there.
  volume?: string;
  path?: string; // inside the volume; a folder on a copy summary
  from?: string; // the ref the bytes were read from (keep, copy); absent on render
  op?: "keep" | "copy" | "render" | string;
  // Absent when the volume is not open to downloads: show the ref only.
  download_path?: string; // /v1/volumes/<volume>/files/<path>
  // A folder copy's summary: this many more files were placed under path
  // without being reported one by one (no sha256, type or download_path).
  more_files?: number;
}

// TranscriptionEventInfo mirrors providers.TranscriptionInfo — the sidecar on a
// `transcription` event: one OCR or speech-to-text pass a File tool call made
// over an inbox file, with what it spent. Never the transcribed text.
export interface TranscriptionEventInfo {
  ref: string; // the source file, volume:inbox:<dir>/<name>
  out?: string; // the Markdown the pass wrote, when it wrote one
  purpose: string; // "ocr" | "stt"
  engine: string; // the configured engine: vision | openai-audio | command | …
  provider?: string; // the pair the engine called, when it called a model
  model?: string;
  pages?: number; // pages sent to an OCR engine
  seconds?: number; // audio sent to a speech-to-text engine
  input_tokens?: number;
  output_tokens?: number;
  cost?: number; // absent when the pair is unpriced (not the same as free)
  currency?: string;
  status: string; // "ok" | "partial" | "failed"
  dry_run?: boolean; // an estimate: no engine was called, nothing was spent
  run_id?: string; // the run whose tool call made the pass
  error?: string; // why it failed or stopped early (failed, or a partial a cap or engine error stopped)
}

export interface AdmissionEventInfo {
  // on queued: the user's cap, or every slot taken; on call_queued: "lane"
  // (every slot of the call lane taken) or "models_in_flight"
  reason?: "user_cap" | "tenant_cap" | "global_cap" | "sub_run_cap" | "walk_limit" | "lane" | "models_in_flight" | string;
  position?: number; // on queued / call_queued: place when queued, 1 = next
  wait_ms?: number; // on admitted / call_admitted: how long it waited
  provider?: string; // on call_*: the provider id the call waits on
  kind?: string; // on call_*: the call lane's model kind ("chat")
}

// CallTiming mirrors providers.CallTiming: how long one model call took, in
// milliseconds. 0/absent means "not measured", never "took no time".
export interface CallTiming {
  duration_ms?: number;
  ttft_ms?: number;
  load_ms?: number;
  prefill_ms?: number;
  decode_ms?: number;
  queue_ms?: number;
}

// EventPayload mirrors providers.Event on the server side. Carried
// inside `TranscriptEvent.event` (the wire shape from
// /v1/sessions/{id}/transcript wraps each row with seq/run_id/ts_ns
// plus the embedded event).
export interface EventPayload {
  type: string;
  text?: string;
  tool_use?: { id: string; name: string; input: unknown };
  // Not sent by the server on any event frame: a tool_result carries its call's
  // id as `tool_use.id`. Read it through lib/toolSettlement, never directly.
  tool_use_id?: string;
  is_error?: boolean;
  stop_reason?: string;
  reasoning?: string;
  usage?: {
    input_tokens?: number;
    output_tokens?: number;
    cache_read_input_tokens?: number;
    cache_creation_input_tokens?: number;
    model?: string;
    // Serving model's context-window ceiling (loop stamps it from
    // Provider.Capabilities()). 0/absent = unknown (e.g. Ollama). Used
    // by the live terminal to render a "context used / max" gauge.
    max_context_tokens?: number;
    // The provider that served this call (after any fallback).
    provider?: string;
    // How long the call took (providers.CallTiming): milliseconds, 0/absent
    // = not measured. Drives the tokens-per-second readout (lib/runMetrics).
    timing?: CallTiming;
  };
  error?: string;
  // The machine-readable half of an `error` frame (errkind.Info on the
  // server). category "cancelled" is a run stopped before it finished, which
  // is not a failure.
  error_info?: { category?: string; is_retryable?: boolean; description?: string };
  // discards_attempt: the failed call had streamed part of its answer, and
  // that part is void (lib/attempts).
  retry?: { provider?: string; attempt?: number; wait_ms?: number; reason?: string; discards_attempt?: boolean };
  fallback?: { discards_attempt?: boolean };
  // interruption_pending sidecar (providers.InterruptionEventInfo): the agent
  // raised a question via the Interruption tool and is now blocked. The run's
  // SSE stream stays open and resumes once the interrupt is resolved (POST
  // /v1/runs/{run_id}/interrupts/{interrupt_id}/resolve). `options`, when
  // present, is the fixed answer set the resolve must match unless
  // `allow_other` is set, when an answer of the person's own is accepted too.
  interruption?: {
    interrupt_id: string;
    kind?: string;
    question?: string;
    options?: string[];
    allow_other?: boolean;
    recommended?: Record<string, number>; // RFC IQ: by option text, above 0 up to 1
    context?: string;
    priority?: string;
    expires_at?: string;
  };
  // "capability_inert" sidecar — a tool the agent holds but cannot use this
  // run. gate "acl" = the caller's access-control rules withheld it (RFC EY);
  // "mcp_discovery" = an MCP server's tools could not be listed (RFC IJ).
  capability_inert?: { tool: string; gate: string; message?: string };
  // "steer" sidecar — an operator-injected steering message drained mid-turn.
  user_input?: { text: string; source?: string; seen_at?: string };
  // "awaiting_input" sidecar — a persistent interactive run parked at end_turn.
  awaiting_input?: { since_turn?: number };
  // "subagent_hold" sidecar — on a parent's stream, a sub-agent it started is
  // held for a verdict ("held") or has ended ("released").
  subagent_hold?: {
    subagent?: string;
    subagent_run_id?: string;
    state?: "held" | "released";
    held_by?: string;
    round?: number;
    status?: string;
  };
  // "context_compaction" sidecar — the conversation before this marker was
  // summarized to free context (interactive compaction).
  context_compaction?: { summary?: string; before_tokens?: number; after_tokens?: number };
  // "context_evict" sidecar — tool results taken out of the context the model
  // is sent: "requested" when the agent asked, "applied" when their text was
  // replaced by stubs. The transcript keeps the full results.
  context_evict?: {
    phase: "requested" | "applied";
    tool_use_ids?: string[];
    reason?: string;
    trigger?: string;
    now?: boolean;
    freed_chars?: number;
  };
  // "limit" sidecar (RFC AW) — a per-scope token-budget crossing. Present on
  // both the live SSE `limit` frame and the persisted `limit` transcript row.
  limit?: LimitEventInfo;
  // "app_call" sidecar — one call a workspace program made through its run.
  app_call?: AppCallEventInfo;
  // Set by the UI only (lib/appCall groupAppCalls), never on the wire: the
  // adjacent app_call events of one workspace binding folded into one row.
  app_calls?: AppCallEventInfo[];
  // "file_captured" sidecar — a file a tool returned, kept in the run's inbox.
  file?: FileCapturedEventInfo;
  // "transcription" sidecar — one OCR or speech-to-text pass a tool call made.
  transcription?: TranscriptionEventInfo;
  // "queued" / "admitted" sidecar — the run waits for a run slot (why, and its
  // place when queued) / got one (how long it waited); on "call_queued" /
  // "call_admitted" the same for one model call, with its provider. Mirrors
  // providers.AdmissionInfo.
  admission?: AdmissionEventInfo;
  // "hook_decision" sidecar — what one hook did to a call, to the run, or to a
  // channel message.
  hook_decision?: HookDecisionEventInfo;
  // "team_decision" sidecar — on a team walk's own run, one visit to a
  // decision state: the transition taken and the model's answer.
  team_decision?: { state: string; visit: number; edge: string; next: string; answer: unknown };
  // "team_step" sidecar — on a team walk's own run, how one step ended.
  team_step?: {
    state: string;
    outcome: "done" | "failed" | "cancelled" | "skipped";
    edge?: string;
    next?: string;
    limit?: "state" | "transition";
    error?: string;
  };
  // "review_verdict" sidecar — how a hold for review ended.
  review_verdict?: { verdict: "approved" | "sent_back" | "rejected" | "expired" | "released"; round: number; at: string };
  // "team_progress" sidecar — on a team walk's own run, the state it enters.
  team_progress?: {
    state: string;
    iteration?: number;
    iteration_limit?: number;
    limit?: "state" | "transition";
    takes?: { from: string; on: string; to: string; taken: number; max_takes: number }[];
  };
}

// HookDecisionEventInfo mirrors providers.HookDecisionInfo. A hook that passed
// a call through reports nothing, so every event is a hook actually acting.
export interface HookDecisionEventInfo {
  hook: string; // "<owner>/<name>"
  phase: string; // a tool phase (pre/post/...), a run phase, or channel_publish
  tool_use_id?: string;
  tool_name?: string;
  channel?: string;
  message_id?: string;
  // deny | rewrite_input | rewrite_output | context | block | hold |
  // unavailable, and a channel hook's release | rewrite_body | drop.
  decision: string;
  fail_mode?: "open" | "closed" | string; // set for "unavailable"
  reason?: string;
  updated_input?: unknown; // rewrite_input: what the tool actually ran with
  additional_context?: string; // context: what was appended
}

// v0.9.x — payloads for event types whose shape doesn't fit
// providers.Event (and is carried via the `payload` sidecar on
// TranscriptEvent rather than `event`).

/** UserInputPayload mirrors the JSON of `[]loop.PromptSegment` —
 *  what the caller supplied as `segments` on POST /v1/runs +
 *  /v1/sessions/{id}/messages. Surfaced as the run's "user input"
 *  card in the Web UI. */
export interface UserInputPayload {
  role: string; // "system" | "user"
  content: Array<{ type: string; text?: string; cacheable?: boolean }>;
}

/** SystemPromptPayload mirrors the v0.9.x system_prompt event
 *  payload — the resolved system prompt + provenance metadata so
 *  operators can see WHICH AgentDef + WHICH SkillDef rows fed in. */
export interface SystemPromptPayload {
  system_prompt: string;
  /** Empty for yaml-only agents (no AgentDef row). Pinned for
   *  sub-runs spawned via the Agent tool with a def_id. */
  agent_def_id?: string;
  /** skillName → active SkillDef def_id. Only present for skills
   *  whose DB-active row supplied the body; static-fallback skills
   *  are absent. */
  skill_def_ids?: Record<string, string>;
}

// TranscriptEvent is one persisted row from
// /v1/sessions/{id}/transcript. The server wraps each providers.Event
// in {seq, run_id, ts_ns, type, event:{...}} — the type field at the
// top level mirrors event.type so consumers can filter without
// digging into the payload, but the actual content lives under
// `event`.
//
// v0.9.x: for event types whose payload doesn't fit providers.Event
// (`user_input`, `system_prompt`), the server surfaces the raw JSON
// via the optional `payload` field. Streaming event types
// (text/tool_call/tool_result/done/...) leave `payload` undefined.
export interface TranscriptEvent {
  seq: number;
  run_id: string;
  ts_ns: number;
  type: string;
  event: EventPayload;
  payload?: UserInputPayload[] | SystemPromptPayload | unknown;
}

export interface TranscriptResponse {
  session: {
    id: string;
    user_id: string;
    agent: string;
    created_at: string;
  };
  events: TranscriptEvent[];
}

const baseURL = ""; // same-origin

// LOGIN_PATH is the SPA login route (router basename is /ui). An
// unauthenticated /v1/* call (401 — missing/expired/invalid bearer
// cookie) bounces here. A 403 (authenticated but insufficient scope) does
// NOT redirect — you're logged in, just not permitted; callers surface it.
const LOGIN_PATH = "/ui/login";

// redirectToLoginOn401 sends the browser to the login page on a 401,
// unless already there (no redirect loop). Returns true when it
// triggered a navigation so callers can stop processing.
function redirectToLoginOn401(status: number): boolean {
  if (status === 401 && window.location.pathname !== LOGIN_PATH) {
    window.location.href = LOGIN_PATH;
    return true;
  }
  return false;
}

// downloadInboxFile saves one file of a run's inbox to the user's machine:
// GET /v1/runs/{run_id}/inbox/{path} with the session cookie, then the bytes as
// a blob through a temporary link, so a refusal (the run ended and its inbox
// went with it) is an error the caller shows, not a downloaded error page. The
// server serves the file as an attachment and never as a type the browser runs.
export async function downloadInboxFile(path: string, filename: string): Promise<void> {
  const resp = await fetch(baseURL + path, { method: "GET", credentials: "same-origin" });
  if (!resp.ok) {
    if (redirectToLoginOn401(resp.status)) return;
    throw apiError(resp.status, resp.statusText, await resp.text());
  }
  const url = URL.createObjectURL(await resp.blob());
  try {
    const a = document.createElement("a");
    a.href = url;
    a.download = filename;
    document.body.appendChild(a);
    a.click();
    a.remove();
  } finally {
    // Revoked after the click has been handled, so the download has its URL.
    setTimeout(() => URL.revokeObjectURL(url), 0);
  }
}

async function jsonFetch<T>(path: string, init?: RequestInit): Promise<T> {
  const resp = await fetch(baseURL + path, {
    credentials: "same-origin",
    ...init,
    headers: {
      Accept: "application/json",
      ...(init?.headers ?? {}),
    },
  });
  if (!resp.ok) {
    if (redirectToLoginOn401(resp.status)) {
      // Navigation underway — return a never-settling promise so the
      // caller doesn't flash an error mid-redirect.
      return new Promise<T>(() => {});
    }
    const body = await resp.text();
    throw apiError(resp.status, resp.statusText, body);
  }
  return resp.json() as Promise<T>;
}

// Principal is the authenticated identity behind the session cookie,
// resolved by GET /v1/_me. Drives the UI's role: super-admin (is_admin)
// sees all tenants' workspaces; a tenant sees only its own.
export interface Principal {
  tenant_id: string;
  subject: string;
  scopes: string[];
  is_admin: boolean;
  legacy: boolean;
  open_mode?: boolean;
  /**
   * Non-secret, booleans-only runtime posture (RFC AU) the UI uses to gate
   * affordances — notably whether a tenant may import a stdio MCP server (host
   * RCE, off by default). Absent on older servers → treat every capability as
   * false (safe default). NEVER carries allowlist contents or any secret.
   */
  capabilities?: ServerCapabilities;
  /** RFC EY access-control rollout mode: compat | shadow | enforce. Absent in open mode. */
  acl_mode?: string;
  /** The caller's groups (transitive); absent when none were resolved. */
  groups?: string[];
  acl_version?: number;
  /**
   * RFC EZ §4: which Web UI pages the caller may reach — per page id, what the
   * server's route gates and access-control lists would say to a request to the
   * page's primary route. Drives the left nav and the Settings tabs; absent on an
   * older server (the role rule decides then).
   */
  effective?: { surfaces?: Record<string, boolean> };
  /** RFC FA: how the caller signed in. status "pending" = awaiting approval. */
  auth?: {
    mode?: string;
    gate?: string;
    amr?: string[];
    auth_time?: string;
    status?: string;
    /** RFC IP: the person's own tenant, when they work in this one as a guest. */
    home_tenant?: string;
  };
  /** The operator's link from a run to its trace, with `{trace_id}` to fill
   *  in (LOOMCYCLE_TRACE_URL_TEMPLATE). Absent when none is configured. */
  trace_url_template?: string;
}

export interface ServerCapabilities {
  /** LOOMCYCLE_MCP_ALLOW_DYNAMIC_STDIO — gates the stdio MCP import path. */
  mcp_allow_dynamic_stdio?: boolean;
  /** Whether any http host allowlist is configured (presence only). */
  http_host_allowlist_configured?: boolean;
  /** Whether this caller may store new or changed code (an agent's code_body,
   *  a code-js hook). Absent on a server without the rule: anyone may. */
  code_authoring?: boolean;
}

// getWhoami resolves the current principal. A 401 redirects to /login via
// jsonFetch (the returned promise never settles), so callers only ever
// see a resolved Principal or a non-auth error.
export function getWhoami(): Promise<Principal> {
  return jsonFetch<Principal>("/v1/_me");
}

// jsonFetchAllowing is a sibling of jsonFetch that does NOT throw on
// the status codes in `allow` — instead it returns a discriminated
// {ok:false, status, body} so the caller can branch. Used by the
// metrics helpers: the /v1/_metrics/* endpoints return 503 when the
// server-side sampler is off (metrics.enabled not true in the yaml), and
// the Activity Monitor wants to render an instructional empty
// state instead of surfacing the 503 as a thrown error.
async function jsonFetchAllowing<T>(
  path: string,
  allow: number[],
  init?: RequestInit,
): Promise<{ ok: true; data: T } | { ok: false; status: number; body: any }> {
  const resp = await fetch(baseURL + path, {
    credentials: "same-origin",
    ...init,
    headers: {
      Accept: "application/json",
      ...(init?.headers ?? {}),
    },
  });
  if (resp.ok) {
    return { ok: true, data: (await resp.json()) as T };
  }
  if (allow.includes(resp.status)) {
    // Best-effort JSON decode; the server's 503 carries an
    // enable_hint string in the body for the metrics path.
    let body: any = null;
    try {
      body = await resp.json();
    } catch {
      // non-JSON body — leave as null
    }
    return { ok: false, status: resp.status, body };
  }
  const text = await resp.text();
  throw apiError(resp.status, resp.statusText, text);
}

export function listAgents(userId: string, status?: string, tenant?: string): Promise<ListAgentsResponse> {
  const params = new URLSearchParams();
  if (status) params.set("status", status);
  // Super-admin tenant-focus; ignored server-side for tenant principals.
  if (tenant) params.set("tenant", tenant);
  const q = params.toString() ? `?${params.toString()}` : "";
  return jsonFetch<ListAgentsResponse>(`/v1/users/${encodeURIComponent(userId)}/agents${q}`);
}

export function getAgent(agentId: string): Promise<Agent> {
  return jsonFetch<Agent>(`/v1/agents/${encodeURIComponent(agentId)}`);
}

// getRun reads ONE run by its run id. getAgent resolves an agent id, which
// every run of that agent shares (every walk of one team, for one), to one of
// those runs; this names the run itself.
export function getRun(runId: string): Promise<Agent> {
  return jsonFetch<Agent>(`/v1/runs/${encodeURIComponent(runId)}`);
}

export function getTranscript(sessionId: string): Promise<TranscriptResponse> {
  return jsonFetch<TranscriptResponse>(`/v1/sessions/${encodeURIComponent(sessionId)}/transcript`);
}

// v0.8.0 Memory admin types — mirrors internal/api/http/memory.go.

export interface MemoryScopeKind {
  name: string;
  description: string;
}

export interface MemoryScopesResponse {
  scopes: MemoryScopeKind[];
}

export interface MemoryScopeIDSummary {
  scope_id: string;
  key_count: number;
  bytes: number;
  updated_at: string;
}

export interface MemoryScopeIDsResponse {
  scope: string;
  scope_ids: MemoryScopeIDSummary[];
}

// MemoryEntry mirrors store.MemoryEntry. value is a parsed JSON value
// (the server stored it as JSONB on Postgres, TEXT-as-JSON on SQLite,
// and re-parsed it on the way out — `unknown` here so the UI can
// pretty-print whatever shape the agent wrote).
export interface MemoryEntry {
  key: string;
  value: unknown;
  expires_at?: string;
  created_at: string;
  updated_at: string;
}

// MemoryEmbeddingMeta is the per-key embedding descriptor returned when
// the keys listing is requested with include_embedding_metadata=true
// (RFC I MR-6). Keys without an embedding are simply absent from the
// embedding_metadata map.
export interface MemoryEmbeddingMeta {
  provider: string;
  model: string;
  dimension: number;
}

export interface MemoryEntriesResponse {
  scope: string;
  scope_id: string;
  entries: MemoryEntry[];
  truncated: boolean;
  // Present only when the caller asked for include_embedding_metadata.
  // Older servers / non-vector stores omit it entirely.
  embedding_metadata?: Record<string, MemoryEmbeddingMeta>;
}

export interface MemoryEntryResponse {
  scope: string;
  scope_id: string;
  entry: MemoryEntry;
}

export function listMemoryScopes(): Promise<MemoryScopesResponse> {
  return jsonFetch<MemoryScopesResponse>("/v1/_memory/scopes");
}

export function listMemoryScopeIDs(scope: string): Promise<MemoryScopeIDsResponse> {
  return jsonFetch<MemoryScopeIDsResponse>(`/v1/_memory/scopes/${encodeURIComponent(scope)}`);
}

export function listMemoryEntries(
  scope: string,
  scopeID: string,
  prefix?: string,
  limit?: number,
  includeEmbeddingMetadata?: boolean,
): Promise<MemoryEntriesResponse> {
  const params = new URLSearchParams();
  if (prefix) params.set("prefix", prefix);
  if (limit) params.set("limit", String(limit));
  if (includeEmbeddingMetadata) params.set("include_embedding_metadata", "true");
  const qs = params.toString();
  return jsonFetch<MemoryEntriesResponse>(
    `/v1/_memory/scopes/${encodeURIComponent(scope)}/${encodeURIComponent(scopeID)}/keys${qs ? "?" + qs : ""}`,
  );
}

export function getMemoryEntry(
  scope: string,
  scopeID: string,
  key: string,
): Promise<MemoryEntryResponse> {
  return jsonFetch<MemoryEntryResponse>(
    `/v1/_memory/scopes/${encodeURIComponent(scope)}/${encodeURIComponent(scopeID)}/keys/${encodeURIComponent(key)}`,
  );
}

// ---- v0.9.0 Vector Memory admin ----
//
// Both endpoints return 503 when the backend lacks vector support
// (LOOMCYCLE_PGVECTOR_ENABLED unset on Postgres / SQLite always) or
// when no embedder is configured. The MemoryView uses
// jsonFetchAllowing(..., [503]) so the UI can render an
// instructional empty state instead of a thrown error banner.

export interface MemoryEmbedModelStats {
  provider: string;
  model: string;
  dimension: number;
  row_count: number;
}

export interface MemoryEmbedStatsResponse {
  scope: string;
  models: MemoryEmbedModelStats[];
  total_embedding_bytes: number;
}

export type MemoryEmbedStatsResult =
  | { ok: true; data: MemoryEmbedStatsResponse }
  | { ok: false; status: number; body: any };

export function listMemoryEmbedStats(scope: string): Promise<MemoryEmbedStatsResult> {
  return jsonFetchAllowing<MemoryEmbedStatsResponse>(
    `/v1/_memory/embed_stats?scope=${encodeURIComponent(scope)}`,
    [503],
  );
}

export interface MemoryReembedCurrentEmbedder {
  provider: string;
  model: string;
  dimension: number;
}

export interface MemoryReembedDryRunResponse {
  scope: string;
  scope_id: string;
  dry_run: true;
  rows_total: number;
  rows_to_reembed: number;
  current_embedder: MemoryReembedCurrentEmbedder;
  sample_keys: string[];
  sample_keys_capped: boolean;
}

export interface MemoryReembedRealResponse {
  scope: string;
  scope_id: string;
  dry_run: false;
  rows_reembedded: number;
  rows_failed: number;
  current_embedder: MemoryReembedCurrentEmbedder;
  failed_keys?: string[];
}

export type MemoryReembedResponse = MemoryReembedDryRunResponse | MemoryReembedRealResponse;

export function reembedMemory(
  scope: string,
  scopeID: string,
  dryRun: boolean,
): Promise<MemoryReembedResponse> {
  const params = new URLSearchParams({
    scope,
    scope_id: scopeID,
    dry_run: String(dryRun),
  });
  return jsonFetch<MemoryReembedResponse>(
    `/v1/_memory/reembed?${params.toString()}`,
    { method: "POST" },
  );
}

export async function cancelAgent(agentId: string, reason?: string): Promise<unknown> {
  const resp = await fetch(`/v1/agents/${encodeURIComponent(agentId)}/cancel`, {
    method: "POST",
    credentials: "same-origin",
    headers: { "Content-Type": "application/json", Accept: "application/json" },
    body: JSON.stringify({ reason: reason ?? "" }),
  });
  if (!resp.ok) {
    const body = await resp.text();
    throw apiError(resp.status, resp.statusText, body);
  }
  return resp.json();
}

// cancelRun stops ONE run by its run id. A team walk is cancelled this way:
// its agent id ("team:<name>") is shared by every walk of the team and is not
// a valid id for the agent routes. For an ordinary run the server stops only
// the current turn of an interactive run and answers 409 not_interactive for
// the rest, so whole-run cancel of those stays on cancelAgent.
export function cancelRun(runId: string, reason?: string): Promise<unknown> {
  return jsonFetch<unknown>(`/v1/runs/${encodeURIComponent(runId)}/cancel`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ reason: reason ?? "" }),
  });
}

// ---- Resident interactive sub-agents (RFC BK P3) -------------------

export async function listResidentChildren(): Promise<{ resident: ResidentChild[] }> {
  return jsonFetch<{ resident: ResidentChild[] }>(`/v1/_resident`);
}

// closeResidentChild terminates a resident child; cancelResidentChildTurn
// turn-cancels its current turn (the child stays alive). run_id = the child's.
export async function closeResidentChild(runId: string): Promise<unknown> {
  return residentAction(runId, "close");
}
export async function cancelResidentChildTurn(runId: string): Promise<unknown> {
  return residentAction(runId, "cancel");
}
async function residentAction(runId: string, op: "close" | "cancel"): Promise<unknown> {
  const resp = await fetch(`/v1/_resident/${encodeURIComponent(runId)}/${op}`, {
    method: "POST",
    credentials: "same-origin",
    headers: { "Content-Type": "application/json", Accept: "application/json" },
  });
  if (!resp.ok) {
    const body = await resp.text();
    throw apiError(resp.status, resp.statusText, body);
  }
  return resp.json();
}

// ---- Interruption (v0.8.16) ----------------------------------------

// OTHER_ANSWER_MAX_CHARS mirrors the server's cap on an answer outside a
// question's options (connector.MaxInterruptOtherAnswerChars, RFC HG).
export const OTHER_ANSWER_MAX_CHARS = 4000;

/** What a paused team walk is waiting on: `walk_pause` on the question it asks. */
export interface WalkPause {
  /** `breakpoint`: stopped before a state dispatches. `iteration_cap`: a state
   *  ran out of iterations. */
  type: "breakpoint" | "iteration_cap" | "transition_cap";
  team: string;
  state: string;
  /** The visit number the state's runs carry. Not set for an iteration cap. */
  state_visit?: number;
  /** The wave being held: its size, and how many of its runs are pending. */
  wave_id?: string;
  wave_size?: number;
  pending?: number;
  /** What each pending run will be asked. Untrusted text: show it as plain
   *  text. */
  prompts?: WalkPausePrompt[];
  /** An iteration cap: how often the state was entered, and its limit. */
  count?: number;
  max_iterations?: number;
  // A transition cap: the used-up transition's label out of `state`, where it leads, its limit.
  transition?: string;
  to?: string;
  max_takes?: number;
  /** The states a `reroute` may name. */
  reroute_to?: string[];
  /** The actions this pause takes. */
  answers: WalkPauseAnswer[];
}

export type WalkPauseAnswer = "continue" | "release" | "reroute" | "abort";

export interface WalkPausePrompt {
  /** The run's place in the wave. */
  index: number;
  agent: string;
  message?: string;
  /** `message` was cut, or left out because the prompts together are too large. */
  truncated?: boolean;
}

/** A typed answer to a team walk's pause: release takes count, reroute state. */
export interface InterruptAction {
  action: WalkPauseAnswer;
  count?: number;
  state?: string;
}

export interface InterruptRow {
  interrupt_id: string;
  run_id: string;
  kind: string;
  status: string;
  question?: string;
  options?: string[]; // server stores as JSON array
  allow_other?: boolean; // RFC HG: with options, an answer outside them is accepted too
  recommended?: Record<string, number>; // RFC IQ: by option text, above 0 up to 1
  walk_pause?: WalkPause; // set on a question a team walk asks while it is paused
  context_data?: string;
  priority: string;
  answer?: string;
  created_at: string;
  expires_at?: string;
  resolved_at?: string;
  resolved_by?: string;
  user_id?: string;
  agent_id?: string;
  agent_name?: string;
}

export interface InterruptListResponse {
  interrupts: InterruptRow[];
  total: number;
}

export function listUserInterrupts(
  userID: string,
  status: string = "pending",
): Promise<InterruptListResponse> {
  return jsonFetch<InterruptListResponse>(
    `/v1/users/${encodeURIComponent(userID)}/interrupts?status=${encodeURIComponent(status)}`,
  );
}

export function listRunInterrupts(
  runID: string,
  status: string = "pending",
): Promise<InterruptListResponse> {
  return jsonFetch<InterruptListResponse>(
    `/v1/runs/${encodeURIComponent(runID)}/interrupts?status=${encodeURIComponent(status)}`,
  );
}

// ---- Team walks ----------------------------------------------------
//
// A team walk is a run (agent_id "team:<name>"); every run it starts carries
// parent_context.walk_id = the walk's run id. These wrap the run-id-addressed
// surfaces the walk view reads and drives.

export interface WalkRunsPage {
  // The walk's own run and its members, oldest first.
  agents: Agent[];
  // "" on the last page.
  next_cursor: string;
}

// listWalkRuns reads one page of a walk's runs (GET /v1/runs?walk_id=).
export function listWalkRuns(walkId: string, cursor?: string, signal?: AbortSignal): Promise<WalkRunsPage> {
  const params = new URLSearchParams({ walk_id: walkId });
  if (cursor) params.set("cursor", cursor);
  return jsonFetch<WalkRunsPage>(`/v1/runs?${params.toString()}`, { signal });
}

// RunStateEvent mirrors connector.RunStateEvent — one run-state transition on
// GET /v1/users/{user_id}/agents/stream.
export interface RunStateEvent {
  run_id: string;
  agent_id: string;
  agent: string;
  user_id: string;
  parent_agent_id?: string;
  parent_run_id?: string;
  status: string;
  stop_reason?: string;
  error?: string;
  ts: string; // RFC3339
  parent_context?: RunParentContext;
  awaited_state?: "channel" | "interrupted" | "review" | "input" | "children" | "";
  awaited_on?: string;
  // When an unruled review hold ends as rejected. Only the stream carries it.
  hold_expires_at?: string;
}

// streamWalkRunStates follows one walk's member runs live
// (GET /v1/users/{user_id}/agents/stream?walk_id=), calling onEvent per
// run_state frame. It resolves when the server closes the stream (it caps a
// connection at about 30 minutes) and rejects on a transport error, so the
// caller owns reconnecting. The walk's OWN run is never on this stream.
export async function streamWalkRunStates(
  userId: string,
  walkId: string,
  onEvent: (e: RunStateEvent) => void,
  signal?: AbortSignal,
): Promise<void> {
  const resp = await fetch(
    `${baseURL}/v1/users/${encodeURIComponent(userId)}/agents/stream?walk_id=${encodeURIComponent(walkId)}`,
    { method: "GET", credentials: "same-origin", signal, headers: { Accept: "text/event-stream" } },
  );
  if (!resp.ok) {
    if (redirectToLoginOn401(resp.status)) {
      return new Promise<void>(() => {});
    }
    const text = await resp.text();
    throw apiError(resp.status, resp.statusText, text);
  }
  if (!resp.body) {
    throw new Error("stream response had no body");
  }
  await pumpSSE(resp.body, (f) => {
    if (f.event !== "run_state") return;
    try {
      onEvent(JSON.parse(f.data) as RunStateEvent);
    } catch {
      // A malformed frame is skipped; the next hydration repairs the view.
    }
  });
}

// RunBreakpoints mirrors breakpointsResponse: a live walk's armed set.
export interface RunBreakpoints {
  run_id: string;
  // Canonical: phase-qualified ("<state>:before_dispatch", "<state>:review").
  // null when nothing is armed: the server encodes an empty set as null.
  armed: string[] | null;
  // Deadline a member hold beginning now gets; 0 = none.
  review_ttl_seconds: number;
}

// getRunBreakpoints reads a LIVE walk's armed set. 404 when the walk is not
// live on this replica (the set lives in memory on the walk's replica).
export function getRunBreakpoints(runId: string): Promise<RunBreakpoints> {
  return jsonFetch<RunBreakpoints>(`/v1/runs/${encodeURIComponent(runId)}/breakpoints`);
}

// setRunBreakpoints REPLACES a live walk's armed set (breakpoints is the whole
// set, not a delta; omitted leaves the arming as it is) and, when sent, the
// review deadline. Disarming a state's review releases its held members.
export function setRunBreakpoints(
  runId: string,
  body: { breakpoints?: string[]; review_ttl_seconds?: number },
): Promise<RunBreakpoints> {
  return jsonFetch<RunBreakpoints>(`/v1/runs/${encodeURIComponent(runId)}/breakpoints`, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
}

// reviewRun rules on a run held for review: approve, or reject — with
// feedback the run revises its answer, without it the run ends rejected.
export function reviewRun(
  runId: string,
  decision: "approve" | "reject",
  feedback?: string,
): Promise<{ run_id: string; decision: string; delivered: boolean }> {
  const body: Record<string, unknown> = { decision };
  if (feedback) body.feedback = feedback;
  return jsonFetch(`/v1/runs/${encodeURIComponent(runId)}/review`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
}

// v0.8.17 — runtime pause / resume / state + snapshot admin.

export interface RuntimeStateResponse {
  state: "running" | "pausing" | "paused";
  paused_runs_count: number;
}

export interface PauseResult {
  state: string;
  duration_ms: number;
  force_cancelled_count: number;
  paused_runs_count: number;
  warnings?: string[];
}

export interface ResumeResult {
  state: string;
  resumed_runs_count: number;
  warnings?: string[];
}

// A timed override of an agent's no-trace mode: until `until`, runs of
// `agent` in `tenant` are stored like any other.
export interface RetentionOverride {
  tenant: string;
  agent: string;
  until: string;
  set_by?: string;
  created_at?: string;
}

export function listRetentionOverrides(): Promise<{ overrides: RetentionOverride[] }> {
  return jsonFetch<{ overrides: RetentionOverride[] }>("/v1/_retention/overrides");
}

export function getRuntimeState(): Promise<RuntimeStateResponse> {
  return jsonFetch<RuntimeStateResponse>("/v1/_state");
}

export async function pauseRuntime(timeoutMs?: number): Promise<PauseResult> {
  const body = timeoutMs && timeoutMs > 0 ? JSON.stringify({ timeout_ms: timeoutMs }) : undefined;
  return postJSON<PauseResult>("/v1/_pause", body);
}

export async function resumeRuntime(): Promise<ResumeResult> {
  return postJSON<ResumeResult>("/v1/_resume", undefined);
}

// Memory rows stranded at the legacy "" tenant. RFC BL added tenant_id to the
// memory table without backfilling pre-existing rows, so anything written before
// the upgrade is unreadable from a tenant-scoped session. Grouping by
// (scope, scope_id) is what lets an operator tell a single-tenant deployment
// (safe to move wholesale) from a multi-tenant one (needs narrowing) — the ""
// partition records no owner.
export interface MemoryOrphanGroup {
  scope: string;
  scope_id: string;
  rows: number;
  collisions: number;
}

export interface MemoryOrphanReport {
  // Empty when no target was chosen (the tenantless discovery call).
  tenant?: string;
  orphaned: number;
  collisions: number;
  skipped_global: number;
  groups?: MemoryOrphanGroup[];
  applied: boolean;
  moved: number;
  // Tenants that hold rows — the valid targets. Returned only by the tenantless
  // dry run, because the server must never guess a destination for a bulk
  // rewrite: a legacy token's own tenant is "default", which holds none of the
  // stranded rows.
  candidate_tenants?: string[];
}

// dryRun defaults to true server-side; passed explicitly here so the call site
// reads as the action it performs rather than relying on an omitted field.
// Omitting the tenant is the discovery call — it lists candidate_tenants and the
// target-independent orphan total, and can never write.
export async function repairTenantMemory(
  tenant: string,
  dryRun: boolean,
  scopeIDs?: string[],
): Promise<MemoryOrphanReport> {
  return postJSON<MemoryOrphanReport>(
    "/v1/_memory/repair-tenant",
    JSON.stringify({
      tenant: tenant || undefined,
      dry_run: dryRun,
      scope_ids: scopeIDs && scopeIDs.length > 0 ? scopeIDs : undefined,
    }),
  );
}

export interface SnapshotListEntry {
  id: string;
  created_at: string;
  label?: string;
  schema_version: number;
  byte_size: number;
}

export interface SnapshotListResponse {
  entries: SnapshotListEntry[];
}

export interface SnapshotCreateResponse {
  id: string;
  created_at: string;
  label?: string;
  schema_version: number;
  byte_size: number;
  // Literal-looking credentials in captured definitions (headers, URLs, stdio
  // env/command/args) and paused runs parked on a pending interrupt, named by
  // location only.
  warnings?: string[];
}

// The server also sends the older typed `*_restored` fields; the UI reads
// only the map, which carries every counter by name. The SPA is served by the
// same binary, so there is no older server to fall back for.
export interface SnapshotRestoreResponse {
  restored: Record<string, number>;
  warnings?: string[];
  // SQL Memory scopes not brought back, with the reason and the tables in the way. The page
  // shows them through the count and the warning each one also has.
  sqlmem_skipped?: { tenant: string; scope: string; scope_id: string; reason: string; tables: { name: string; reason: string }[] }[];
}

export function listSnapshots(limit = 200, labelContains = ""): Promise<SnapshotListResponse> {
  const q = new URLSearchParams();
  if (limit > 0) q.set("limit", String(limit));
  if (labelContains) q.set("label_contains", labelContains);
  const path = q.toString() ? `/v1/_snapshots?${q}` : "/v1/_snapshots";
  return jsonFetch<SnapshotListResponse>(path);
}

export async function createSnapshot(label?: string): Promise<SnapshotCreateResponse> {
  const body = label ? JSON.stringify({ label }) : undefined;
  return postJSON<SnapshotCreateResponse>("/v1/_snapshots", body);
}

export async function deleteSnapshot(id: string): Promise<void> {
  const resp = await fetch(baseURL + `/v1/_snapshots/${encodeURIComponent(id)}`, {
    method: "DELETE",
    credentials: "same-origin",
  });
  if (!resp.ok) {
    const body = await resp.text();
    throw apiError(resp.status, resp.statusText, body);
  }
}

// exportSnapshotURL returns the URL the browser can navigate to (or
// the user can right-click + "save link as…") to download the
// envelope. The server sets Content-Disposition so the browser names
// the file using the snapshot id.
export function exportSnapshotURL(id: string): string {
  return baseURL + `/v1/_snapshots/${encodeURIComponent(id)}/export`;
}

// SnapshotDetail is one stored snapshot with its envelope: what GET
// /v1/_snapshots/{id} returns.
export interface SnapshotDetail extends SnapshotListEntry {
  json_content: SnapshotEnvelope;
}

// SnapshotEnvelope is read loosely: the UI counts each section's rows and never
// interprets a section's fields, so a section added later shows up unchanged.
export interface SnapshotEnvelope {
  schema_version?: number;
  created_at?: string;
  checksum?: string;
  sections?: Record<string, unknown>;
}

export function getSnapshot(id: string): Promise<SnapshotDetail> {
  return jsonFetch<SnapshotDetail>(`/v1/_snapshots/${encodeURIComponent(id)}`);
}

// restoreSnapshot restores a stored snapshot by id, the server reading the
// envelope from its own store.
export function restoreSnapshot(id: string, includeHistory = false): Promise<SnapshotRestoreResponse> {
  return postJSON<SnapshotRestoreResponse>(
    `/v1/_snapshots/${encodeURIComponent(id)}/restore`,
    JSON.stringify({ include_history: includeHistory }),
  );
}

export async function restoreSnapshotFromText(
  envelopeJSON: string,
  includeHistory = false,
): Promise<SnapshotRestoreResponse> {
  let parsed: unknown;
  try {
    parsed = JSON.parse(envelopeJSON);
  } catch (e) {
    throw new Error(`envelope is not valid JSON: ${e instanceof Error ? e.message : String(e)}`);
  }
  return postJSON<SnapshotRestoreResponse>(
    "/v1/_snapshots/inline/restore",
    JSON.stringify({ include_history: includeHistory, json: parsed }),
  );
}

async function postJSON<T>(path: string, body: string | undefined): Promise<T> {
  const resp = await fetch(baseURL + path, {
    method: "POST",
    credentials: "same-origin",
    headers: body
      ? { "Content-Type": "application/json", Accept: "application/json" }
      : { Accept: "application/json" },
    body,
  });
  if (!resp.ok) {
    const raw = await resp.text();
    throw apiError(resp.status, resp.statusText, raw);
  }
  return resp.json() as Promise<T>;
}

// The auth guard (RFC JB): attacks on sign-in, for an admin only.
export interface AuthGuardAttack {
  id: string;
  target: string;
  running: boolean;
  started_at: string;
  active_at: string;
  ended_at?: string;
  surfaces: string[];
  credentials: number;
  sources: number;
  guesses: number;
  would_refuse: number;
  would_refuse_right: number;
}

export interface AuthGuardSource {
  id: string;
  /** Known only while the answering replica remembers it. */
  address?: string;
  caught_at: string;
  caught_until: string;
  target: string;
  credentials: number;
  real_credential_at?: string;
}

export interface AuthGuardEmailState {
  state: "pending" | "sending" | "sent" | "failed";
  at?: string;
  error?: string;
}

export interface AuthGuardAlarm {
  id: string;
  kind: "attack_started" | "attack_ended" | "caught_source_real_credential" | "team_walk_stopped";
  attack_id?: string;
  source_id?: string;
  address?: string;
  target: string;
  created_at: string;
  seen_at?: string;
  seen_by?: string;
  email?: AuthGuardEmailState;
}

export interface AuthGuardView {
  mode: string;
  blocking: boolean;
  attacks: AuthGuardAttack[];
  caught: AuthGuardSource[];
  alarms: AuthGuardAlarm[];
  email?: {
    host: string;
    port: number;
    tls: string;
    username?: string;
    password_env?: string;
    password_set: boolean;
    from: string;
    to: string[];
    last?: AuthGuardEmailState;
  };
}

export async function getAuthGuard(): Promise<AuthGuardView> {
  return jsonFetch<AuthGuardView>("/v1/_authguard");
}

// postNoContent sends a POST that answers 204.
async function postNoContent(path: string, body?: unknown): Promise<void> {
  const resp = await fetch(baseURL + path, {
    method: "POST",
    credentials: "same-origin",
    headers: { "Content-Type": "application/json", Accept: "application/json" },
    body: JSON.stringify(body ?? {}),
  });
  if (!resp.ok) throw apiError(resp.status, resp.statusText, await resp.text());
}

export async function markAuthAlarmSeen(id: string): Promise<void> {
  return postNoContent(`/v1/_authguard/alarms/${encodeURIComponent(id)}/seen`);
}

export async function releaseAuthSource(id: string): Promise<void> {
  return postNoContent("/v1/_authguard/release", { id });
}

export async function sendAuthGuardTestEmail(): Promise<{ sent_to: number; refused: number }> {
  return postJSON("/v1/_authguard/email/test", undefined);
}

// ───────────────────────────────────────────────────────────────────────────
// RFC AM — Path + Document console (off-run substrate endpoints).
//
// The Web UI drives the Path VFS (RFC AL) and chunked-graph Documents (RFC AK)
// through the off-run endpoints POST /v1/_path and POST /v1/_document. Scope +
// tenant are resolved server-side from the authenticated principal
// (substrateAdminUserCtx) — the browser never sends them as authority; `scope`
// is only the subtree SELECTOR (which of the principal's own trees). The
// console defaults to `user` scope so its tree lines up with the principal's
// own agent runs (user_id = principal.subject). `agent` scope is operator-private
// off-run. Documents support agent|user|TENANT — tenant since loomcycle v1.41.0,
// and this declaration is the fourth independent copy of that fact (the others
// live in @loomcycle/client's DocumentToolInput, @loomcycle/explorer's DocScope,
// and the runtime's own schema). Three of the four were stale, which is how a
// tenant-scope document came to list in the Path tree and open with no chunks: the
// viewer narrowed the browse scope against a type that had nowhere to put
// "tenant", so it became "user" and the chunk query looked in the wrong store.

export type PathScope = "agent" | "user" | "tenant";
export type DocScope = "agent" | "user" | "tenant";

// BrowseScope is an optional override for the off-run Path/Document endpoints
// (RFC AS): which subject's tree (scopeId → ?scope_id=) and, for an admin, which
// tenant (tenant → ?tenant=). Both are CALLER-AUTHORITATIVE only in the sense
// that the SERVER re-checks them — a substrate:tenant principal's ?tenant= is
// ignored (confined to its own tenant); scope_id picks any subject it may see.
// Unset fields are omitted, so the server falls back to the caller's own
// subject (byte-identical to the pre-RFC-AS behaviour).
export interface BrowseScope {
  scopeId?: string;
  tenant?: string;
}

// PathEntry is one dirent in an `ls` listing.
export interface PathEntry {
  name: string;
  kind: string; // directory | document | volume_mount | memory_entry
  full_path: string;
  resource_ref?: unknown;
  has_children?: boolean; // a non-directory with names beneath it
}

// substratePost POSTs a tool op to an off-run substrate endpoint. A 200 returns
// the tool's JSON result verbatim; a 422 tool refusal carries {code,error,tool}
// — surface the human-readable `error` (e.g. "Documents require SQL Memory").
async function substratePost<T>(path: string, body: unknown, browse?: BrowseScope): Promise<T> {
  let url = baseURL + path;
  if (browse && (browse.scopeId || browse.tenant)) {
    const q = new URLSearchParams();
    if (browse.scopeId) q.set("scope_id", browse.scopeId);
    if (browse.tenant) q.set("tenant", browse.tenant);
    url += `?${q.toString()}`;
  }
  const resp = await fetch(url, {
    method: "POST",
    credentials: "same-origin",
    headers: { "Content-Type": "application/json", Accept: "application/json" },
    body: JSON.stringify(body),
  });
  if (resp.ok) return resp.json() as Promise<T>;
  if (redirectToLoginOn401(resp.status)) return new Promise<T>(() => {});
  throw apiError(resp.status, resp.statusText, await resp.text(), { serverMessage: true });
}

// pathLs lists a path (recursive: the subtree, flat). The runtime pages every
// listing — a clipped one reports truncated + next_cursor — so this returns only
// the FIRST page. The Path tree view does not use it: it lists per directory
// through @loomcycle/explorer's data layer, which follows the cursor.
export function pathLs(
  path: string,
  scope: PathScope,
  recursive = false,
  browse?: BrowseScope,
): Promise<{ path: string; entries: PathEntry[] }> {
  return substratePost("/v1/_path", { op: "ls", path, scope, recursive }, browse);
}

// pathMkdir materializes an empty `directory` dirent (RFC AM); idempotent.
export function pathMkdir(
  path: string,
  scope: PathScope,
  browse?: BrowseScope,
): Promise<{ ok: boolean; created: boolean; path: string }> {
  return substratePost("/v1/_path", { op: "mkdir", path, scope }, browse);
}

// pathMv renames/relocates a dirent (atomic; cascades a subtree; no-clobber).
export function pathMv(
  from: string,
  to: string,
  scope: PathScope,
  browse?: BrowseScope,
): Promise<{ ok: boolean }> {
  return substratePost("/v1/_path", { op: "mv", path: from, to, scope }, browse);
}

// pathRm removes a dirent (recursive required for a non-empty branch). Removes
// the path entry only — backing resources are deleted via their own tool.
export function pathRm(
  path: string,
  scope: PathScope,
  recursive = false,
  browse?: BrowseScope,
): Promise<{ ok: boolean; n_removed: number }> {
  return substratePost("/v1/_path", { op: "rm", path, scope, recursive }, browse);
}

// documentCreate makes a new chunked-graph Document and names it in the Path
// tree at `path`. Requires SQL Memory on the runtime; a not-enabled runtime
// returns a tool refusal surfaced by substratePost.
export function documentCreate(
  title: string,
  path: string,
  scope: DocScope,
  browse?: BrowseScope,
): Promise<{ document_id: string; root_chunk_id: string; title: string; path?: string }> {
  return substratePost("/v1/_document", { op: "create_document", title, path, scope }, browse);
}

// documentDelete removes a Document by id: SQL rows + Memory bodies + the Path
// dirent, cascading its chunks (RFC AK).
export function documentDelete(
  id: string,
  scope: DocScope,
  browse?: BrowseScope,
): Promise<{ deleted: boolean; document_id: string; n_chunks_deleted: number }> {
  return substratePost("/v1/_document", { op: "delete_document", id, scope }, browse);
}

// DeletedEntry is one deletion still restorable (Document list_deleted, RFC
// HW): a document, or a chunk subtree of a live document (chunk_id set). Times
// are unix nanoseconds; held_bytes is what it holds against the scope's quota
// until the sweep removes it.
export interface DeletedEntry {
  document_id: string;
  chunk_id?: string;
  title: string;
  paths?: string[];
  deleted_at: number;
  deleted_by: string;
  restorable_until: number;
  chunk_count: number;
  held_bytes: number;
}

export interface DeletedListing {
  documents: DeletedEntry[];
  chunks: DeletedEntry[];
  truncated: boolean;
  retention_days: number;
  held_bytes: number;
}

// documentListDeleted lists what a scope's deletes still keep (RFC HW).
export function documentListDeleted(scope: DocScope, browse?: BrowseScope): Promise<DeletedListing> {
  return substratePost("/v1/_document", { op: "list_deleted", scope }, browse);
}

// documentRestore brings back a deleted document (id, optionally under a new
// path) or a deleted chunk subtree (chunk_id).
export function documentRestore(
  target: { id?: string; chunk_id?: string; path?: string },
  scope: DocScope,
  browse?: BrowseScope,
): Promise<{ restored: boolean; document_id: string; chunks_restored: number; paths?: string[] }> {
  return substratePost("/v1/_document", { op: "restore_document", scope, ...target }, browse);
}

// ChunkRow is the structural record returned by query_chunks (no body — kept
// light; fetch the body with documentGetChunk).
export interface ChunkRow {
  id: string;
  document_id: string;
  parent_id?: string;
  position: number;
  title: string;
  type?: string;
  status?: string;
  revision: number;
}
// ChunkDetail adds the Markdown body + typed fields (from get_chunk).
export interface ChunkDetail extends ChunkRow {
  body: string;
  fields?: unknown;
}

// documentQueryChunks lists a document's chunks (structure only). limit caps at
// 1000 server-side — adequate for the viewer's per-document trees.
export function documentQueryChunks(
  documentId: string,
  scope: DocScope,
  browse?: BrowseScope,
): Promise<{ chunks: ChunkRow[] }> {
  return substratePost(
    "/v1/_document",
    {
      op: "query_chunks",
      document_id: documentId,
      scope,
      limit: 1000,
    },
    browse,
  );
}

// DocumentRow is one query_documents row (metadata only).
export interface DocumentRow {
  document_id: string;
  title: string;
  root_chunk_id: string;
  type?: string;
  status?: string;
}

// documentQueryDocuments lists the documents in a scope, optionally only those
// named at/under a Path prefix (under_path). Returns the first `limit` (the
// server caps at 1000), ordered by title.
export function documentQueryDocuments(
  scope: DocScope,
  underPath?: string,
  limit = 1000,
): Promise<{ documents: DocumentRow[] }> {
  const body: Record<string, unknown> = { op: "query_documents", scope, limit };
  if (underPath) body.under_path = underPath;
  return substratePost("/v1/_document", body);
}

// RetentionReport is GET /v1/_retention — what the sweeper is configured to do, and
// (for an admin) how much the current settings would match right now.
//
// A tenant operator sees the configuration without the `purgeable` preview; the handler
// strips it. Absent counts therefore mean "not shown to you", never "zero".
export interface RetentionReport {
  admin: boolean;
  enabled: boolean;
  // True when a config reload changed the yaml's retention: the other fields
  // describe the running sweeper, which changes only at a restart. Absent
  // when the two agree.
  pending_restart?: boolean;
  interval_ms: number;
  defs_mode: string;
  defs_max_age_ms: number;
  defs_keep_last_n: number;
  chats_mode: string;
  chats_max_age_ms: number;
  chats_internal_max_age_ms: number;
  mem_mode: string;
  mem_max_age_ms: number;
  mem_content_mode: string;
  mem_content_max_age_ms: number;
  empty_dossier_mode: string;
  empty_dossier_max_age_ms: number;
  export_dir?: string;
  purgeable?: Record<string, number>;
  sqlmem_gc?: Record<string, unknown>;
}

// ErasureReport is GET /v1/_erasure — what the deployment holds about one subject,
// in three tiers.
//
// The tiers are not degrees of confidence, they are degrees of REACH: tier 1 is what an
// erasure deletes, tier 2 is subject-keyed data nothing deletes yet, and tier 3 is what
// a subject-keyed delete cannot reach at all. A UI that summed them would report a
// deletion far larger than the one it performs.
export interface ErasureTier {
  counts: Record<string, number>;
  total: number;
}

// ErasureAccess names the access an erasure removes (or, in a report or a dry run, would
// remove): the groups the subject leaves, the lists bound to it, and its member tokens,
// revoked by def id and name — never a bearer value.
export interface ErasureAccess {
  groups: string[];
  lists: string[];
  tokens: { def_id: string; name: string }[];
}

export interface ErasureReportResponse {
  tenant: string;
  subject: string;
  tier1_covered: ErasureTier;
  tier2_uncovered: ErasureTier;
  tier3_residue: {
    rows: number;
    scopes?: string[];
    sessions_examined: number;
    truncated?: boolean;
  };
  notes?: string[];
  // Absent from a server older than v1.122.0.
  access?: ErasureAccess;
  errors?: string[];
}

export interface ErasureResult {
  tenant: string;
  subject: string;
  dry_run: boolean;
  deleted: Record<string, number>;
  retained: Record<string, string>;
  residue?: ErasureReportResponse["tier3_residue"];
  errors?: string[];
  notes?: string[];
  access?: ErasureAccess;
}

export function getErasureReport(subject: string, tenant?: string): Promise<ErasureReportResponse> {
  const q = new URLSearchParams({ subject });
  // An ADMIN token must name the tenant: a subject id is only meaningful within one, and
  // the same string in two tenants is two different people. The server refuses rather
  // than defaulting, so this forwards an explicitly empty value when asked to.
  if (tenant !== undefined) q.set("tenant", tenant);
  return jsonFetch<ErasureReportResponse>(`/v1/_erasure?${q.toString()}`);
}

// executeErasure runs (or previews) the deletion. `confirm` must equal the subject for a
// live run — enforced by the server, mirrored by the console.
export function executeErasure(
  subject: string,
  opts: { dryRun: boolean; confirm?: string; tenant?: string },
): Promise<ErasureResult> {
  const q = new URLSearchParams();
  if (opts.tenant !== undefined) q.set("tenant", opts.tenant);
  const qs = q.toString();
  return jsonFetch<ErasureResult>(`/v1/_erasure${qs ? "?" + qs : ""}`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ subject, dry_run: opts.dryRun, confirm: opts.confirm ?? "" }),
  });
}

export function getRetentionReport(): Promise<RetentionReport> {
  return jsonFetch<RetentionReport>("/v1/_retention");
}

export function documentGetChunk(id: string, scope: DocScope, browse?: BrowseScope): Promise<ChunkDetail> {
  return substratePost("/v1/_document", { op: "get_chunk", id, scope }, browse);
}

// documentUpdateChunk applies an optimistic-concurrency update — pass the
// chunk's current `revision`; a stale revision rejects with a "revision
// conflict" error (surfaced by substratePost) the editor reloads on.
export function documentUpdateChunk(
  id: string,
  revision: number,
  patch: { body?: string; fields?: unknown; title?: string; status?: string; type?: string },
  scope: DocScope,
  browse?: BrowseScope,
): Promise<ChunkDetail> {
  return substratePost("/v1/_document", { op: "update_chunk", id, revision, scope, ...patch }, browse);
}

// documentExportMd renders the document to Markdown. includeMetadata=true is
// round-trippable (HTML-comment metadata + edges); false is clean human MD.
export function documentExportMd(
  documentId: string,
  scope: DocScope,
  includeMetadata: boolean,
  browse?: BrowseScope,
): Promise<{ markdown: string; title: string; document_id: string }> {
  return substratePost(
    "/v1/_document",
    {
      op: "export_md",
      document_id: documentId,
      scope,
      include_metadata: includeMetadata,
    },
    browse,
  );
}

/** Where a user's profile document lives, in their user scope. */
export const USER_PROFILE_PATH = "/memory/user_root";

/** A user's profile as Markdown. `provisioned: false` is a user who has saved none
 *  yet: the text is then the template it starts from, and there is no document_id. */
export interface UserProfile {
  markdown: string;
  title: string;
  document_id?: string;
  provisioned?: false;
}

export function loadUserProfile(browse?: BrowseScope): Promise<UserProfile> {
  return substratePost(
    "/v1/_document",
    { op: "export_md", path: USER_PROFILE_PATH, scope: "user", include_metadata: false },
    browse,
  );
}

/** The first save of a profile: it creates the document. A saved one is edited as
 *  any other document, by its chunks. */
export function createUserProfile(markdown: string, browse?: BrowseScope): Promise<{ document_id: string }> {
  return substratePost(
    "/v1/_document",
    { op: "import_md", path: USER_PROFILE_PATH, scope: "user", markdown },
    browse,
  );
}

// AuditEvent mirrors wireEvent in internal/api/http/events_audit.go.
// Payload is left as `unknown` because event payloads vary by type
// (text / tool_call / tool_result / usage / done / …); the audit
// view stringifies + pretty-prints them rather than decoding.
export interface AuditEvent {
  seq: number;
  session_id: string;
  run_id: string;
  timestamp: string;
  type: string;
  payload: unknown;
}

export interface ListEventsResponse {
  events: AuditEvent[];
  /** Only on a page read without a cursor; stops at 10,000 (total_capped). */
  total?: number;
  total_capped?: boolean;
  limit: number;
  /** Absent on the last page. */
  next_cursor?: string;
}

export interface ListEventsParams {
  type?: string;
  from?: string;
  to?: string;
  limit?: number;
  cursor?: string;
}

export function listEvents(params: ListEventsParams = {}): Promise<ListEventsResponse> {
  const q = new URLSearchParams();
  if (params.type) q.set("type", params.type);
  if (params.from) q.set("from", params.from);
  if (params.to) q.set("to", params.to);
  if (params.limit !== undefined) q.set("limit", String(params.limit));
  if (params.cursor) q.set("cursor", params.cursor);
  const qs = q.toString();
  return jsonFetch<ListEventsResponse>(`/v1/_events${qs ? "?" + qs : ""}`);
}

export async function resolveInterrupt(
  runID: string,
  interruptID: string,
  answer: string | InterruptAction,
  resolvedBy: string = "webui",
): Promise<unknown> {
  const resp = await fetch(
    `/v1/runs/${encodeURIComponent(runID)}/interrupts/${encodeURIComponent(interruptID)}/resolve`,
    {
      method: "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json", Accept: "application/json" },
      body: JSON.stringify({
        kind: "question",
        ...(typeof answer === "string" ? { answer } : answer),
        resolved_by: resolvedBy,
      }),
    },
  );
  if (!resp.ok) {
    const body = await resp.text();
    throw apiError(resp.status, resp.statusText, body);
  }
  return resp.json();
}

// --- v0.8.21 Process-resource metrics ---
//
// ProcessSample mirrors the server's ProcessSample row. Optional
// system_* fields are populated only when metrics.collect_system is true
// — null/undefined on installs where the operator didn't opt in.
// The UI detects system-availability by inspecting the first
// non-null row.
export interface ProcessSample {
  sampled_at: string;
  active_runs: number;
  queued_runs: number;
  loomcycle_rss_bytes: number;
  loomcycle_heap_alloc_bytes: number;
  loomcycle_heap_inuse_bytes: number;
  loomcycle_num_goroutines: number;
  loomcycle_cpu_pct_x100: number;
  system_cpu_pct_x100?: number | null;
  system_mem_used_mb?: number | null;
  system_mem_available_mb?: number | null;
}

export interface SamplesResponse {
  samples: ProcessSample[];
  next_cursor?: string;
}

export interface SummaryBucket {
  at: string;
  mean_rss_bytes: number;
  max_rss_bytes: number;
  p95_cpu_pct_x100: number;
  active_runs_max: number;
  sample_count: number;
}

export interface SummaryResponse {
  period: "1h" | "24h" | "7d";
  buckets: SummaryBucket[];
}

// MetricsResult is the typed-disabled discriminated union returned
// by the metrics helpers. The page's render branch reads this:
//   if (r.disabled) → show MetricsDisabledEmpty with enableHint
//   else            → render charts from r.data
//
// We deliberately don't throw on 503 — the disabled state is a
// LEGITIMATE runtime mode, not an error.
export type MetricsResult<T> =
  | { disabled: false; data: T }
  | { disabled: true; enableHint: string };

export const DEFAULT_METRICS_DISABLED_HINT =
  "set metrics.enabled: true in the yaml and restart loomcycle";

function asMetricsResult<T>(
  r: { ok: true; data: T } | { ok: false; status: number; body: any },
): MetricsResult<T> {
  if (r.ok) return { disabled: false, data: r.data };
  const hint =
    (r.body && typeof r.body.enable_hint === "string"
      ? r.body.enable_hint
      : null) ?? DEFAULT_METRICS_DISABLED_HINT;
  return { disabled: true, enableHint: hint };
}

export interface MetricsSamplesParams {
  since?: string;
  until?: string;
  limit?: number;
  cursor?: string;
}

export async function getMetricsSamples(
  params: MetricsSamplesParams = {},
): Promise<MetricsResult<SamplesResponse>> {
  const q = new URLSearchParams();
  if (params.since) q.set("since", params.since);
  if (params.until) q.set("until", params.until);
  if (params.limit !== undefined) q.set("limit", String(params.limit));
  if (params.cursor) q.set("cursor", params.cursor);
  const qs = q.toString();
  const r = await jsonFetchAllowing<SamplesResponse>(
    `/v1/_metrics/samples${qs ? "?" + qs : ""}`,
    [503],
  );
  return asMetricsResult(r);
}

export async function getMetricsSummary(
  period: "1h" | "24h" | "7d",
): Promise<MetricsResult<SummaryResponse>> {
  const r = await jsonFetchAllowing<SummaryResponse>(
    `/v1/_metrics/summary?period=${encodeURIComponent(period)}`,
    [503],
  );
  return asMetricsResult(r);
}

// ---- v0.9.x Introspection — Library + Channels + Agent sub-views ----

// Substrate name summary — same shape across AgentDef / SkillDef /
// MCPServerDef and the v0.24.0 families (Webhook / A2A / MemoryBackend).
// Returned by the GET /v1/_*/names endpoints.
export interface DefNameSummary {
  name: string;
  version_count: number;
  active_def_id?: string;
  latest_version: number;
  last_updated: string;
  // Tenant-isolated families (RFC N) return one summary row per
  // (name, tenant). Absent / "" in legacy/open mode. List rows must be
  // keyed on name+tenant_id to avoid collisions in multi-tenant deploys.
  tenant_id?: string;
}

export interface DefNamesResponse {
  names: DefNameSummary[];
}

// Substrate row — what `op:list` returns inside its `versions: []`
// array. Same fields across AgentDef / SkillDef / MCPServerDef so the
// UI's lineage tree can render any of them with one component.
export interface DefRow {
  def_id: string;
  name: string;
  version: number;
  parent_def_id?: string;
  description?: string;
  retired?: boolean;
  bootstrapped_from_static?: boolean;
  content_sha256?: string;
  created_at: string;
  created_by_agent_id?: string;
  created_by_run_id?: string;
  definition?: unknown;
  // A webhook's version the caller may not read: no definition.
  redacted?: boolean;
}

export interface DefListByNameResponse {
  name: string;
  versions: DefRow[];
}

export interface ChannelDescriptor {
  name: string;
  description?: string;
  scope?: string;
  semantic?: string;
  publisher?: string;
  period?: string;
  default_ttl?: number;
  max_messages?: number;
  // Breakpoint: publishes are stored but never delivered until released.
  hold?: boolean;
  // Hooks that decide each message before any reader sees it.
  hooks?: Record<string, unknown[]>;
  // The outbound webhooks each message is delivered to (RFC HX). On an
  // operator yaml channel shown to a tenant operator, names only.
  webhooks?: ChannelWebhookBinding[];
  message_count: number;
  // Held for a release, and waiting for the channel's hooks (both in message_count).
  held_count?: number;
  awaiting_hooks_count?: number;
  oldest_visible_at?: string;
  newest_visible_at?: string;
  // v0.11.5: "yaml" (operator yaml, immutable from UI),
  // "runtime" (substrate, CRUD-mutable), "orphan" (no declaration —
  // just persisted messages from a removed/renamed channel).
  // "document": a document's change feed (documents/<id>/chunks), hidden by default.
  // "workspace": a workspace's own channel (RFC HL), declared on the workspace
  // and read-only here; `workspace` says which and how.
  source?: "yaml" | "runtime" | "orphan" | "document" | "workspace" | string;
  workspace?: ChannelWorkspace;
}

// ChannelWebhookBinding binds a channel to an outbound webhook (RFC HX): every
// message published is queued for it. params are literal values for the
// webhook's parameters; a message never supplies one.
export interface ChannelWebhookBinding {
  name: string;
  params?: Record<string, string | number | boolean>;
}

// ChannelWorkspace is a workspace's own channel's declaration in the listing.
// The agent names the channel @<name>/<channel>; the store keeps it as
// _ws/<id>/<channel>.
export interface ChannelWorkspace {
  id: string;
  name: string;
  // Only to a caller who sees every tenant.
  tenant_id?: string;
  state: string;
  owner_run_id?: string;
  channel: string;
  // app: the application publishes, the agent reads; agent: the reverse;
  // runtime: the runtime's notices on _runtime.
  from: "app" | "agent" | "runtime" | string;
  wake?: boolean;
  listen?: boolean;
  max_per_minute?: number;
  max_bytes?: number;
  schema?: unknown;
}

export interface ListChannelsResponse {
  channels: ChannelDescriptor[];
}

export interface ChannelMessageItem {
  id: string;
  value: unknown;
  published_at: string;
  // A workspace channel's page names who wrote each message: _workspace_app
  // (the application), _system (the runtime) or the agent's user.
  published_by?: string;
}

export interface ChannelPeekResponse {
  channel: string;
  messages: ChannelMessageItem[];
}

export interface ChannelCursorEntry {
  channel: string;
  scope: string;
  scope_id: string;
  cursor: string;
  updated_at: string;
}

export interface AgentChannelsResponse {
  channels: ChannelCursorEntry[];
}

// ---- Library v2 (unified — yaml + substrate merged) ----

// LibraryEntry is one row of the v0.9.x /v1/_library/* endpoints. It
// merges substrate name-summary fields with cfg-side staticDefinition,
// plus the source discriminator (computed server-side from
// in_static + in_substrate booleans).
export interface LibraryEntry {
  name: string;
  source: "static-only" | "dynamic-only" | "both";
  in_static: boolean;
  in_substrate: boolean;
  version_count: number;
  active_def_id?: string;
  latest_version?: number;
  last_updated?: string;
  /** Agents only (soft reclaim): live (non-retired) version count, and
   *  whether the active pointer references a retired row. A name with
   *  live_version_count === 0 and no live active is "inactive" — badged,
   *  and reclaimable by a fresh create. Absent for skills + mcp-servers. */
  live_version_count?: number;
  active_retired?: boolean;
  /** Agents only: the context window, in tokens, a run of this agent starts
   *  with (the resolved provider's window, lowered by the agent's own
   *  max_context_tokens). Absent when unknown. */
  context_window?: number;
  /**
   * Static-side definition payload. Same JSON shape as the substrate
   * body (snake_case keys mirroring lookup.SubstrateAgentDef /
   * skillDefOverlay / mcpServerOverlay) so the same renderer consumes
   * both static and dynamic sources. Omitted when in_static is false.
   */
  static_definition?: unknown;
}

export interface LibraryListResponse {
  entries: LibraryEntry[];
}

export function listLibraryAgents(): Promise<LibraryListResponse> {
  return jsonFetch<LibraryListResponse>("/v1/_library/agents");
}

export function listLibrarySkills(): Promise<LibraryListResponse> {
  return jsonFetch<LibraryListResponse>("/v1/_library/skills");
}

export function listLibraryMcpServers(): Promise<LibraryListResponse> {
  return jsonFetch<LibraryListResponse>("/v1/_library/mcp-servers");
}

// ---- Schedules (v1.x RFC E) ----

// ScheduleListEntry mirrors the server-side wire shape. Same merged
// pattern as LibraryEntry: yaml-defined entries carry static_definition
// inline; substrate-defined entries carry active_def_id + version
// counters; entries present in both have source="both" and both sets
// of fields populated.
export interface ScheduleListEntry {
  name: string;
  source: "static-only" | "dynamic-only" | "both";
  in_static: boolean;
  in_substrate: boolean;
  version_count?: number;
  active_def_id?: string;
  latest_version?: number;
  last_updated?: string;
  static_definition?: unknown;
  /** The active version's recorded owner: whose (tenant, subject) rules
   *  narrow each fire. token_retired is true when the token that wrote the
   *  schedule no longer authenticates; the schedule still fires (RFC HO D7).
   *  Absent when no token was recorded or its status is not yours to see. */
  acl_owner?: {
    tenant_id: string;
    subject: string;
    token_def_id?: string;
    token_retired?: boolean;
  };
}

export interface ScheduleListResponse {
  entries: ScheduleListEntry[];
}

export function listSchedules(): Promise<ScheduleListResponse> {
  return jsonFetch<ScheduleListResponse>("/v1/_schedules/list-all");
}

// ScheduleStateView is the runtime telemetry row — last/next + status.
// Sensitive substrate-stored fields (user_credentials) NEVER appear
// here; they live only behind POST /v1/_scheduledef {op:"get"}.
export interface ScheduleStateView {
  def_id: string;
  last_run_at?: string;
  last_run_id?: string;
  // completed | failed | cancelled | rejected | running (a run is in
  // flight) | skipped_overlap (a slot found one still going) | skipped*
  last_status?: string;
  last_error?: string;
  next_run_at: string;
  paused_until?: string;
  fire_count?: number;
  // The last slot claim: which slot, which replica, when.
  slot_at?: string;
  claimed_by?: string;
  claimed_at?: string;
  finished_at?: string;
  // Present while a catch_up_max backlog drains: its newest slot.
  catch_up_until?: string;
  // Slots the last outage dropped (older than catch_up_max).
  missed_slots?: number;
  // Every run the schedule started and has not finished.
  active_runs?: ScheduleActiveRun[];
}

export interface ScheduleActiveRun {
  def_id: string;
  run_id: string;
  slot_at: string;
  catch_up?: boolean;
  started_at: string;
  claimed_by?: string;
}

export function getScheduleState(defID: string): Promise<ScheduleStateView> {
  return jsonFetch<ScheduleStateView>(`/v1/_schedules/${encodeURIComponent(defID)}/state`);
}

// ---- Schedule admin mutations (run-now / pause / resume) ----

export function scheduleRunNow(defID: string): Promise<{ def_id: string; scheduled: string }> {
  return jsonFetch(`/v1/_schedules/${encodeURIComponent(defID)}/run-now`, { method: "POST" });
}

export function schedulePause(defID: string): Promise<{ def_id: string; paused: boolean }> {
  return jsonFetch(`/v1/_schedules/${encodeURIComponent(defID)}/pause`, { method: "POST" });
}

export function scheduleResume(defID: string): Promise<{ def_id: string; paused: boolean }> {
  return jsonFetch(`/v1/_schedules/${encodeURIComponent(defID)}/resume`, { method: "POST" });
}

// ---- Schedule substrate ops (uses the existing POST /v1/_scheduledef) ----

// ScheduleDefRow mirrors the row envelope returned by the ScheduleDef
// tool's create / fork / get ops. Field shape matches store.ScheduleDefRow
// on the wire.
export interface ScheduleDefRow {
  def_id: string;
  name: string;
  version: number;
  parent_def_id?: string;
  description?: string;
  created_at: string;
  created_by_agent_id?: string;
  retired: boolean;
  bootstrapped_from_static: boolean;
  promoted?: boolean;
  definition?: Record<string, unknown>;
  // A version the caller may not read: no definition.
  redacted?: boolean;
}

export interface ScheduleDefListResponse {
  name: string;
  versions: ScheduleDefRow[];
}

// scheduleDefGet fetches one def by def_id. Used by the UI's detail
// pane to render the substrate-side definition (including user_id,
// cron, on_complete, user_credentials — all of which the list endpoint
// deliberately omits).
export function scheduleDefGet(defID: string): Promise<ScheduleDefRow> {
  return jsonFetch<ScheduleDefRow>("/v1/_scheduledef", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ op: "get", def_id: defID }),
  });
}

// scheduleDefList fetches all versions of a name — drives the lineage
// tree on the detail pane.
export function scheduleDefList(name: string): Promise<ScheduleDefListResponse> {
  return jsonFetch<ScheduleDefListResponse>("/v1/_scheduledef", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ op: "list", name }),
  });
}

// scheduleDefCreate authors a brand-new schedule from scratch (no
// parent). The overlay carries agent + schedule (cron) + prompt +
// credentials; the server validates agent-required and the
// cron-XOR-user_tier_schedules invariant. `promote` flips the active
// pointer to the new version on create (the standalone-create default).
export function scheduleDefCreate(input: {
  name: string;
  overlay: Record<string, unknown>;
  description?: string;
  promote?: boolean;
}): Promise<ScheduleDefRow> {
  return jsonFetch<ScheduleDefRow>("/v1/_scheduledef", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ op: "create", ...input }),
  });
}

// scheduleDefActivate re-activates an older version. ScheduleDef has
// NO standalone promote op (see scheduledef.go: "schedules'
// fork-auto-promote model makes a separate promote step unnecessary"),
// so activating a prior version is a zero-overlay fork from it — the
// new version inherits the parent's definition and becomes active.
export function scheduleDefActivate(name: string, parentDefID: string): Promise<ScheduleDefRow> {
  return scheduleDefFork({ name, parent_def_id: parentDefID, overlay: {} });
}

// scheduleDefFork creates a new version from an existing parent. The
// overlay carries the user-supplied fields (user_id, user_tier,
// user_credentials, optional cron override). Returns the new fork row.
export function scheduleDefFork(input: {
  name: string;
  parent_def_id?: string;
  overlay: Record<string, unknown>;
  description?: string;
}): Promise<ScheduleDefRow> {
  return jsonFetch<ScheduleDefRow>("/v1/_scheduledef", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ op: "fork", ...input }),
  });
}

// scheduleDefRetire flips the retired flag (true to retire, false to
// un-retire). Returns {def_id, retired}.
export function scheduleDefRetire(defID: string, retired: boolean): Promise<{ def_id: string; retired: boolean }> {
  return jsonFetch("/v1/_scheduledef", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ op: "retire", def_id: defID, retired }),
  });
}

// ScheduleHook mirrors mergedScheduleHook on the substrate side. Three
// closed-set kinds: channel.publish, mcp.call, memory.set. Kind-
// specific fields are required by the server-side validator; the type
// here keeps everything optional because the actual presence depends
// on `kind`.
export interface ScheduleHook {
  kind: "channel.publish" | "mcp.call" | "memory.set";
  // channel.publish:
  channel?: string;
  payload?: Record<string, unknown>;
  include_result?: boolean;
  // mcp.call:
  server?: string;
  tool?: string;
  args?: Record<string, unknown>;
  // memory.set:
  scope?: "agent" | "user" | "global";
  key?: string;
}

// scheduleDefAddHook appends a hook to a def's on_complete list,
// persisting as a new fork version with auto-promote. The substrate
// validates the hook (kind enum + kind-specific required fields)
// server-side; malformed hooks refuse with SubstrateToolRefusedError.
export function scheduleDefAddHook(defID: string, hook: ScheduleHook): Promise<ScheduleDefRow> {
  return jsonFetch<ScheduleDefRow>("/v1/_scheduledef", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ op: "add_hook", def_id: defID, hook }),
  });
}

// scheduleDefRemoveHook removes the hook at hook_index from a def's
// on_complete list, persisting as a new fork version with auto-promote.
// hook_index is 0-based and refers to the index in the PARENT
// version's list; out-of-range refuses.
export function scheduleDefRemoveHook(defID: string, hookIndex: number): Promise<ScheduleDefRow> {
  return jsonFetch<ScheduleDefRow>("/v1/_scheduledef", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ op: "remove_hook", def_id: defID, hook_index: hookIndex }),
  });
}

// ---- Legacy /names fetchers (substrate-only) ----
//
// Kept for the existing Library UI v1 surface + any external adapter
// consumers that pinned the substrate-only wire shape. Library UI v2
// uses listLibrary{Agents,Skills,McpServers} above.

export function listAgentDefNames(): Promise<DefNamesResponse> {
  return jsonFetch<DefNamesResponse>("/v1/_agentdef/names");
}

export function listSkillDefNames(): Promise<DefNamesResponse> {
  return jsonFetch<DefNamesResponse>("/v1/_skilldef/names");
}

export function listMcpServerDefNames(): Promise<DefNamesResponse> {
  return jsonFetch<DefNamesResponse>("/v1/_mcpserverdef/names");
}

// v0.24.0 "Integrations" families — same /names wire shape as the
// three above. These have no unified /v1/_library/* endpoint, so the
// UI drives its list from /names + per-name lineage (op:list).
export function listWebhookDefNames(): Promise<DefNamesResponse> {
  return jsonFetch<DefNamesResponse>("/v1/_webhookdef/names");
}

export function listA2AServerCardDefNames(): Promise<DefNamesResponse> {
  return jsonFetch<DefNamesResponse>("/v1/_a2aservercarddef/names");
}

export function listA2AAgentDefNames(): Promise<DefNamesResponse> {
  return jsonFetch<DefNamesResponse>("/v1/_a2aagentdef/names");
}

export function listMemoryBackendDefNames(): Promise<DefNamesResponse> {
  return jsonFetch<DefNamesResponse>("/v1/_memorybackenddef/names");
}

export function listDocumentSourceDefNames(): Promise<DefNamesResponse> {
  return jsonFetch<DefNamesResponse>("/v1/_documentsourcedef/names");
}

// ---- Teams (RFC AP / BD) ----
//
// TeamDefs are the agent-team workflow graphs. The Teams view lists them
// (/v1/_teamdef/names) and renders a selected team's Mermaid stateDiagram
// via the render_diagram op (POST /v1/_teamdef). Read-only.
export interface TeamNameSummary {
  name: string;
  tenant_id?: string;
  version_count: number;
  active_def_id?: string;
  latest_version: number;
  last_updated?: string;
  live_version_count?: number;
  active_retired?: boolean;
  // "config" when the active version is one the server's configuration wrote
  // into the shared tenant (a `teams:` entry): it is changed in the yaml.
  active_source?: "config";
}

export interface ListTeamsResponse {
  names: TeamNameSummary[] | null;
}

export function listTeams(): Promise<ListTeamsResponse> {
  return jsonFetch<ListTeamsResponse>("/v1/_teamdef/names");
}

// listHookDefNames lists the HookDefs the caller may see (tenant-scoped
// server-side), one row per name and tenant. `names` is null when empty.
export function listHookDefNames(): Promise<{ names: DefNameSummary[] | null }> {
  return jsonFetch<{ names: DefNameSummary[] | null }>("/v1/_hookdef/names");
}

export interface TeamDiagram {
  name: string;
  def_id: string;
  format: string;
  diagram: string;
}

// TeamRef names the team a diagram is drawn for. With defId the server draws
// THAT version, whichever tenant owns it (an administrator may read any
// tenant's; anyone else only their own). Without it the server resolves the
// name's active version in the CALLER's tenant, so another tenant's team is
// "not found" even to an administrator: pass defId whenever one is known.
export interface TeamRef {
  name: string;
  defId?: string;
}

// renderTeamDiagram returns a stored team version's Mermaid stateDiagram-v2
// source (with the colour scheme baked in). highlightState (optional) marks one
// state with a bold outline — e.g. a chunk's current state.
export function renderTeamDiagram(team: TeamRef, highlightState?: string): Promise<TeamDiagram> {
  const body: Record<string, unknown> = team.defId
    ? { op: "render_diagram", def_id: team.defId }
    : { op: "render_diagram", name: team.name };
  if (highlightState) body.highlight_state = highlightState;
  return jsonFetch<TeamDiagram>("/v1/_teamdef", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
}

export interface CreatedTeam {
  def_id: string;
  name: string;
  version: number;
}

// createTeam authors a TeamDef (op=create). `overlay` is the graph object
// ({entry, states, transitions, max_iterations?, colors?}). The graph is
// validated server-side; an invalid graph refuses (422) with the reason.
export function createTeam(name: string, overlay: unknown): Promise<CreatedTeam> {
  return jsonFetch<CreatedTeam>("/v1/_teamdef", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ op: "create", name, overlay }),
  });
}

// forkTeam saves an edited graph as a NEW version of an existing team (op=fork)
// and makes it the ACTIVE version. With no parent_def_id the server forks the
// name's active def; the overlay (a full graph) replaces it. Validated
// server-side (422 with the reason).
//
// promote is explicit because op=fork does not promote by default: without it
// a save stored a version that nothing ran — Run, a schedule or a webhook kept
// starting the old one.
export function forkTeam(name: string, overlay: unknown): Promise<CreatedTeam> {
  return jsonFetch<CreatedTeam>("/v1/_teamdef", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ op: "fork", name, overlay, promote: true }),
  });
}

export interface TeamDefDetail {
  def_id: string;
  name: string;
  version: number;
  retired?: boolean;
  content_sha256?: string;
  // The stored graph ({entry, states, transitions, colors?, ...}) — the editable
  // definition loaded into the Teams editor. The server stores it as a
  // json.RawMessage, so it arrives INLINED as an object (not a JSON string).
  definition: unknown;
  // "config" on a version the server's configuration wrote (RFC GS).
  source?: "config";
}

// getTeamDef fetches one version's full record incl. the editable `definition`
// JSON (op=get by def_id). Used to load a selected team into the editor.
export function getTeamDef(defId: string): Promise<TeamDefDetail> {
  return jsonFetch<TeamDefDetail>("/v1/_teamdef", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ op: "get", def_id: defId }),
  });
}

// deleteTeam hard-removes a whole team by name (all versions + active pointer),
// scoped to the caller's tenant (op=delete). Teams are runtime-only, so this is
// how an operator clears an obsolete/test team.
export function deleteTeam(name: string): Promise<{ name: string; deleted: boolean }> {
  return jsonFetch("/v1/_teamdef", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ op: "delete", name }),
  });
}

// runTeam starts a walk of a team's active version (op=run, mode=detach): the
// server checks `input` against the entry state's input form, then returns the
// walk's run id at once while the walk continues in the background. A refused
// input is a 422 whose message (surfaced by substratePost) names the field.
// `vars` sets declared variables for this walk; omitted, every one keeps its
// default.
export function runTeam(
  name: string,
  input: string,
  vars?: Record<string, string>,
): Promise<{ name: string; def_id: string; run_id: string; status: string }> {
  const body: Record<string, unknown> = { op: "run", name, input, mode: "detach" };
  if (vars) body.vars = vars;
  return substratePost("/v1/_teamdef", body);
}

// One problem with an unsaved team, from verifyTeamDraft. `severity`: refused
// (a save would refuse it; `detail` is its exact text), unrunnable (it would be
// stored but a walk could not run it), advisory (worth reading, stops nothing).
// `path` is the JSON path of the value at fault in the definition.
export interface TeamDraftIssue {
  kind: string;
  severity: "refused" | "unrunnable" | "advisory";
  detail: string;
  path?: string;
  state?: string;
  field?: string;
  channel?: string;
  agent?: string;
  skill?: string;
  side?: string;
}

export interface TeamDraftVerification {
  name: string;
  valid: boolean;
  runnable: boolean;
  checked_as: "create" | "fork";
  parent_def_id?: string;
  content_sha256?: string;
  // matches: a version is deployed and the draft hashes the same.
  matches: boolean;
  deployed: boolean;
  issues: TeamDraftIssue[];
}

// verifyTeamDraft checks an UNSAVED team the way a create or fork of it would
// be judged (op=verify + overlay) and writes nothing. It answers with every
// problem at once rather than refusing, so a draft that cannot be saved is a
// result, not an error. `as` says which save it stands for.
export function verifyTeamDraft(
  name: string,
  overlay: unknown,
  as: "create" | "fork",
): Promise<TeamDraftVerification> {
  return jsonFetch<TeamDraftVerification>("/v1/_teamdef", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ op: "verify", name, overlay, as }),
  });
}

// previewTeamDiagram renders a DRY-RUN diagram from an unsaved graph overlay
// (op=render_diagram + overlay) — the server syntax-checks + renders without
// persisting. Backs the editor's "refresh diagram". Throws (422) on an invalid
// graph with the reason.
export function previewTeamDiagram(
  name: string,
  overlay: unknown,
  highlightState?: string,
): Promise<TeamDiagram> {
  const body: Record<string, unknown> = { op: "render_diagram", name, overlay };
  if (highlightState) body.highlight_state = highlightState;
  return jsonFetch<TeamDiagram>("/v1/_teamdef", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
}

// listDefVersionsByName uses the existing op-discriminated POST
// endpoint with `{op:"list", name}` to retrieve every version of one
// declared name. Used by the Library UI when an operator clicks into
// a name to inspect its lineage.
export function listDefVersionsByName(
  kind: SubstrateKind,
  name: string,
): Promise<DefListByNameResponse> {
  return jsonFetch<DefListByNameResponse>(`/v1/_${kind}`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ op: "list", name }),
  });
}

// ---- v0.10.4 Substrate admin mutations (Library admin UI) ----
//
// Thin wrappers around the existing POST /v1/_{agentdef,skilldef,
// mcpserverdef} endpoints (v0.8.22 + v0.9.x). All ops dispatch through
// the same op-discriminated body shape. On refusal the substrate
// returns HTTP 422 + `{"code":"tool_refused","error":"<text>","tool":"X"}`;
// jsonFetch surfaces this as a thrown Error whose message contains
// the JSON body — callers parse for the human-readable text.

export type SubstrateKind =
  | "agentdef"
  | "skilldef"
  | "mcpserverdef"
  | "webhookdef"
  | "a2aservercarddef"
  | "a2aagentdef"
  | "memorybackenddef"
  // RFC CE remote-document-source substrate — create/fork/promote/retire, like
  // memorybackenddef.
  | "documentsourcedef"
  // RFC AH dynamic volume substrate. Flat (no versioning): the only ops are
  | "volumedef"; // create / delete / purge — not the create/fork/promote/retire lifecycle.

export function createDef(
  kind: SubstrateKind,
  name: string,
  overlay: Record<string, unknown>,
  promote: boolean,
  description?: string,
): Promise<DefRow> {
  const body: Record<string, unknown> = { op: "create", name, overlay, promote };
  if (description) body.description = description;
  return substrateDispatch<DefRow>(kind, body);
}

export function forkDef(
  kind: SubstrateKind,
  name: string,
  overlay: Record<string, unknown>,
  promote: boolean,
  parentDefID?: string,
  description?: string,
): Promise<DefRow> {
  const body: Record<string, unknown> = {
    op: "fork",
    name,
    overlay,
    promote,
  };
  if (parentDefID) body.parent_def_id = parentDefID;
  if (description) body.description = description;
  return substrateDispatch<DefRow>(kind, body);
}

export function promoteDef(kind: SubstrateKind, defID: string): Promise<unknown> {
  return substrateDispatch<unknown>(kind, { op: "promote", def_id: defID });
}

// WebhookDeliveries is a webhook's delivery counts, as WebhookDef op=get
// returns them in status.deliveries: every replica's, written every 30
// seconds. They belong to the webhook's name in its tenant, not one version.
export interface WebhookDeliveries {
  accepted: number;
  duplicate: number;
  ping: number;
  ignored: number;
  filtered: number;
  refused: Record<string, number>;
  other?: Record<string, number>;
  last_at?: string;
}

// getWebhookDeliveries reads a webhook's delivery counts through its def_id;
// null when the server reports none.
export async function getWebhookDeliveries(defID: string): Promise<WebhookDeliveries | null> {
  const res = await substrateDispatch<{ status?: { deliveries?: WebhookDeliveries } }>("webhookdef", {
    op: "get",
    def_id: defID,
  });
  return res.status?.deliveries ?? null;
}

export function retireDef(kind: SubstrateKind, defID: string): Promise<unknown> {
  return substrateDispatch<unknown>(kind, {
    op: "retire",
    def_id: defID,
    retired: true,
  });
}

// rediscoverMcpServerDef is MCP-only. Re-runs the upstream MCP server's
// tools/list handshake, refreshes the cached discovered_tools, and
// forks+promotes a new version with the refreshed snapshot.
export function rediscoverMcpServerDef(name: string): Promise<DefRow> {
  return substrateDispatch<DefRow>("mcpserverdef", {
    op: "rediscover",
    name,
  });
}

function substrateDispatch<T>(
  kind: SubstrateKind,
  body: Record<string, unknown>,
): Promise<T> {
  return jsonFetch<T>(`/v1/_${kind}`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
}

// ---- RFC HM Amendment 4 stored design systems (DesignSystemDef) ----
//
// A tenant's own FluidUI design systems, versioned like skill definitions, on
// the op-discriminated POST /v1/_designsystemdef. The tenant is the caller's
// (server-side); `check` validates and resolves a design without storing it,
// which the editor's live preview draws.

export const BUILTIN_DESIGNS = ["loom", "paper", "slate", "bloom", "mono", "clear"] as const;

export interface DesignNameSummary {
  name: string;
  version_count: number;
  live_version_count: number;
  latest_version: number;
  active_def_id?: string;
  active_version?: number;
  last_updated: string;
}

export interface DesignVersion {
  def_id: string;
  name: string;
  version: number;
  parent_def_id?: string;
  description?: string;
  content_sha256: string;
  created_at: string;
  retired: boolean;
  definition?: Record<string, unknown>;
  promoted?: boolean;
}

export interface ResolvedDesignTheme {
  scheme: string;
  label?: string;
  tokens: Record<string, string>;
}

// ResolvedDesign is a checked design as the page draws it: every value the
// server's own normalised form (colours as #rrggbb[aa], lengths in px, font
// roles as stacks), never the author's text.
export interface ResolvedDesign {
  label?: string;
  description?: string;
  tokens: Record<string, string>;
  attrs: Record<string, string>;
  themes: Record<string, ResolvedDesignTheme>;
  theme_order: string[];
  default_theme: string;
}

function designSystemDef<T>(body: Record<string, unknown>): Promise<T> {
  return substratePost<T>("/v1/_designsystemdef", body);
}

export async function listDesigns(): Promise<DesignNameSummary[]> {
  const res = await designSystemDef<{ names: DesignNameSummary[] | null }>({ op: "list" });
  return res.names ?? [];
}

export async function listDesignVersions(name: string): Promise<DesignVersion[]> {
  const res = await designSystemDef<{ versions: DesignVersion[] | null }>({ op: "list", name });
  return res.versions ?? [];
}

// getDesign reads a version by def_id, or by name a built-in whole (builtin:
// true) or the name's active version.
export function getDesign(by: { def_id: string } | { name: string }): Promise<DesignVersion & { builtin?: boolean }> {
  return designSystemDef({ op: "get", ...by });
}

export function checkDesign(
  design: unknown,
  name?: string,
): Promise<{ ok: boolean; resolved: ResolvedDesign; content_sha256: string }> {
  return designSystemDef({ op: "check", design, ...(name ? { name } : {}) });
}

// saveDesign stores a new version: create for a name with no version yet,
// fork (over its active version) for one that has.
export function saveDesign(
  op: "create" | "fork",
  name: string,
  design: unknown,
  description: string,
  promote: boolean,
): Promise<DesignVersion> {
  return designSystemDef({ op, name, design, promote, ...(description ? { description } : {}) });
}

export function promoteDesign(defID: string): Promise<{ def_id: string; promoted: boolean }> {
  return designSystemDef({ op: "promote", def_id: defID });
}

export function retireDesign(defID: string, retired: boolean): Promise<{ def_id: string; retired: boolean }> {
  return designSystemDef({ op: "retire", def_id: defID, retired });
}

// ---- RFC HM Amendment 5 tenant fonts (FontDef) ----
//
// A tenant's own WOFF2 font families on the op-discriminated POST
// /v1/_fontdef, written by tenant operators only. A face travels as base64
// (data) or names a file the tenant already stored (sha256); the server
// checks each file and keeps the tenant's font bytes within its bound.

export interface FontFaceRecord {
  weight: number;
  style: "normal" | "italic";
  unicode_range?: string;
  sha256: string;
  size: number;
}

export interface FontDefinition {
  family: string;
  license: string;
  faces: FontFaceRecord[];
}

export interface FontNameSummary {
  name: string;
  version_count: number;
  live_version_count: number;
  latest_version: number;
  active_def_id?: string;
  active_version?: number;
  last_updated: string;
}

export interface FontVersion {
  def_id: string;
  name: string;
  version: number;
  parent_def_id?: string;
  description?: string;
  content_sha256: string;
  created_at: string;
  created_by?: string;
  retired: boolean;
  definition: FontDefinition;
  promoted?: boolean;
}

// FontFaceUpload is one face of a create or fork: a new file as base64, or a
// stored one by its hash.
export interface FontFaceUpload {
  weight: number;
  style: "normal" | "italic";
  unicode_range?: string;
  data?: string;
  sha256?: string;
}

function fontDef<T>(body: Record<string, unknown>): Promise<T> {
  return substratePost<T>("/v1/_fontdef", body);
}

export async function listFonts(): Promise<{ names: FontNameSummary[]; used_bytes: number; limit_bytes: number }> {
  const res = await fontDef<{ names: FontNameSummary[] | null; used_bytes: number; limit_bytes: number }>({ op: "list" });
  return { names: res.names ?? [], used_bytes: res.used_bytes, limit_bytes: res.limit_bytes };
}

export async function listFontVersions(name: string): Promise<FontVersion[]> {
  const res = await fontDef<{ versions: FontVersion[] | null }>({ op: "list", name });
  return res.versions ?? [];
}

// saveFont stores a new version: create for a name with no version yet, fork
// over its active version otherwise (faces then replace the parent's).
export function saveFont(
  op: "create" | "fork",
  font: { name: string; family: string; license: string; faces: FontFaceUpload[]; description?: string; promote: boolean },
): Promise<FontVersion> {
  const { description, ...rest } = font;
  return fontDef({ op, ...rest, ...(description ? { description } : {}) });
}

export function promoteFont(defID: string): Promise<{ def_id: string; promoted: boolean }> {
  return fontDef({ op: "promote", def_id: defID });
}

export function retireFont(defID: string, retired: boolean): Promise<{ def_id: string; retired: boolean }> {
  return fontDef({ op: "retire", def_id: defID, retired });
}

export function getFontFace(sha256: string): Promise<{ sha256: string; size: number; data: string }> {
  return fontDef({ op: "face", sha256 });
}

// ---- RFC HX outbound webhooks (POST /v1/_outboundwebhookdef) ----
//
// The endpoints a tenant's agents may call (an agent's `webhooks` grant names
// them) and its channels may deliver to. Versioned like the other defs, but
// owned at a LEVEL: the tenant's (the default) or one user's. The tool takes
// the whole definition as `definition` (not an overlay), and its refusals name
// the field, so they are shown as the server wrote them (substratePost).

export type OutboundWebhookLevel = "tenant" | "user";

// OutboundLevel is whose definitions a name-keyed op reads or writes. The
// tenant is always the caller's, stamped by the server.
export interface OutboundLevel {
  level: OutboundWebhookLevel;
  userId?: string;
}

export type OutboundDeliveryState = "queued" | "delivered" | "failed" | "dead";

export interface OutboundWebhookNameSummary {
  name: string;
  version_count: number;
  live_version_count: number;
  latest_version: number;
  active_def_id?: string;
  last_updated: string;
}

export interface OutboundWebhookDefRow {
  def_id: string;
  name: string;
  level: OutboundWebhookLevel;
  user_id: string;
  version: number;
  parent_def_id: string;
  description: string;
  content_sha256: string;
  created_at: string;
  created_by: string;
  retired: boolean;
  // Absent from a list of versions; get returns it.
  definition?: Record<string, unknown>;
  promoted?: boolean;
}

export interface OutboundWebhookTestResult {
  def_id: string;
  name: string;
  version: number;
  delivery_id: string;
  status: number;
  ok: boolean;
  // Masked as a call's response is; cut at max_response_bytes.
  body: string;
  duration_ms: number;
  headers?: Record<string, string>;
  truncated?: boolean;
}

// One queued send: how it is doing, never its body or parameters.
export interface OutboundWebhookDelivery {
  delivery_id: string;
  name: string;
  state: OutboundDeliveryState;
  attempts: number;
  queued_at: string;
  last_status?: number;
  last_error?: string;
  next_attempt_at?: string;
  gives_up_at?: string;
  finished_at?: string;
  mode: string;
  def_id: string;
  run_id: string;
}

export interface OutboundWebhookDeliveries {
  name: string;
  deliveries: OutboundWebhookDelivery[];
  // Present when the page was full: the `before` of the next page.
  next_before?: string;
}

function outboundWebhookDef<T>(body: Record<string, unknown>): Promise<T> {
  return substratePost<T>("/v1/_outboundwebhookdef", body);
}

function levelArgs(l: OutboundLevel): Record<string, unknown> {
  return l.level === "user" ? { level: "user", user_id: l.userId ?? "" } : {};
}

export async function listOutboundWebhookNames(l: OutboundLevel): Promise<OutboundWebhookNameSummary[]> {
  const r = await outboundWebhookDef<{ names?: OutboundWebhookNameSummary[] | null }>({ op: "list", ...levelArgs(l) });
  return r.names ?? [];
}

export async function listOutboundWebhookVersions(l: OutboundLevel, name: string): Promise<OutboundWebhookDefRow[]> {
  const r = await outboundWebhookDef<{ versions?: OutboundWebhookDefRow[] | null }>({ op: "list", name, ...levelArgs(l) });
  return r.versions ?? [];
}

export function getOutboundWebhookDef(defID: string): Promise<OutboundWebhookDefRow> {
  return outboundWebhookDef<OutboundWebhookDefRow>({ op: "get", def_id: defID });
}

export interface OutboundWebhookWrite {
  level: OutboundLevel;
  name: string;
  definition: Record<string, unknown>;
  description?: string;
  promote: boolean;
  // fork only: the version to fork (default the name's active one).
  parentDefID?: string;
}

export function createOutboundWebhookDef(w: OutboundWebhookWrite): Promise<OutboundWebhookDefRow> {
  return outboundWebhookDef<OutboundWebhookDefRow>(writeBody("create", w));
}

export function forkOutboundWebhookDef(w: OutboundWebhookWrite): Promise<OutboundWebhookDefRow> {
  return outboundWebhookDef<OutboundWebhookDefRow>(writeBody("fork", w));
}

function writeBody(op: "create" | "fork", w: OutboundWebhookWrite): Record<string, unknown> {
  const body: Record<string, unknown> = { op, name: w.name, definition: w.definition, promote: w.promote, ...levelArgs(w.level) };
  if (w.description) body.description = w.description;
  if (op === "fork" && w.parentDefID) body.parent_def_id = w.parentDefID;
  return body;
}

export function promoteOutboundWebhookDef(defID: string): Promise<unknown> {
  return outboundWebhookDef<unknown>({ op: "promote", def_id: defID });
}

// retired false brings a retired version back (it is not made active again:
// that is a promote).
export function retireOutboundWebhookDef(defID: string, retired: boolean): Promise<unknown> {
  return outboundWebhookDef<unknown>({ op: "retire", def_id: defID, retired });
}

export function deleteOutboundWebhookDef(defID: string): Promise<unknown> {
  return outboundWebhookDef<unknown>({ op: "delete", def_id: defID });
}

// testOutboundWebhookDef sends ONE REAL request through a version.
export function testOutboundWebhookDef(
  defID: string,
  params: Record<string, string>,
  body: unknown,
): Promise<OutboundWebhookTestResult> {
  const req: Record<string, unknown> = { op: "test", def_id: defID };
  if (Object.keys(params).length > 0) req.params = params;
  if (body !== undefined) req.body = body;
  return outboundWebhookDef<OutboundWebhookTestResult>(req);
}

export function listOutboundWebhookDeliveries(
  l: OutboundLevel,
  name: string,
  opts: { state?: OutboundDeliveryState | ""; before?: string; limit?: number } = {},
): Promise<OutboundWebhookDeliveries> {
  const req: Record<string, unknown> = { op: "deliveries", name, ...levelArgs(l) };
  if (opts.state) req.state = opts.state;
  if (opts.before) req.before = opts.before;
  if (opts.limit) req.limit = opts.limit;
  return outboundWebhookDef<OutboundWebhookDeliveries>(req);
}

// ---- RFC AH Phase 4 Volumes (Web UI volume management) ----
//
// Reads come from two ADDITIVE, tenant-scoped endpoints; CRUD reuses the
// existing POST /v1/_volumedef op-discriminated dispatch. A VolumeDef is FLAT
// (no versions / promote / retire) — the op set is create / delete / purge.

export type VolumeMode = "rw" | "ro";

// PersistentVolumeEntry is one row of GET /v1/_volumes. STATIC rows
// (source="static") are operator yaml — read-only from the UI; DYNAMIC rows
// (source="dynamic") are the caller-tenant's VolumeDefs — create/delete/purge.
export interface PersistentVolumeEntry {
  name: string;
  source: "static" | "dynamic";
  path: string;
  mode: VolumeMode | string;
  /** Static volume the operator flagged default:true. Dynamic rows: false. */
  default: boolean;
  /** Static volume that is the operator-blessed parent dynamic volumes are
   *  provisioned inside. Dynamic rows: false. */
  dynamic_root: boolean;
  /** Set for dynamic rows (substrate-stamped); absent/"" for static volumes. */
  created_at?: string;
}

export interface PersistentVolumesResponse {
  entries: PersistentVolumeEntry[];
}

// EphemeralVolumeEntry is one row of GET /v1/_volumes/ephemeral — a live,
// run-scoped volume auto-purged at run completion.
export interface EphemeralVolumeEntry {
  name: string;
  root_run_id: string;
  path: string;
  mode: VolumeMode | string;
  created_at: string;
}

export interface EphemeralVolumesResponse {
  entries: EphemeralVolumeEntry[];
}

// listVolumes fetches the merged persistent volume universe for the caller's
// tenant: static cfg volumes (the shared bind floor) + the tenant's dynamic
// VolumeDefs. Tenant scoping is server-side (authoritative principal).
export function listVolumes(): Promise<PersistentVolumesResponse> {
  return jsonFetch<PersistentVolumesResponse>("/v1/_volumes");
}

// listEphemeralVolumes fetches the caller-tenant's live ephemeral volumes.
export function listEphemeralVolumes(): Promise<EphemeralVolumesResponse> {
  return jsonFetch<EphemeralVolumesResponse>("/v1/_volumes/ephemeral");
}

// VolumeDefRow mirrors the {name, path, mode, created_at} the VolumeDef tool
// returns on create. The runtime DERIVES the path (the caller never supplies a
// host path), so create takes only name + mode.
export interface VolumeDefRow {
  name: string;
  path?: string;
  mode?: string;
  created_at?: string;
  updated_at?: string;
}

// createVolume provisions a dynamic VolumeDef (name + mode only — the runtime
// derives the path inside the operator-blessed dynamic_root). Idempotent: a
// re-create with the same name updates the mode.
export function createVolume(name: string, mode: VolumeMode): Promise<VolumeDefRow> {
  return substrateDispatch<VolumeDefRow>("volumedef", { op: "create", name, mode });
}

// deleteVolume is NON-destructive — it unmaps the volume (removes the row) but
// LEAVES the files on disk. Mirrors the tool's `delete` op.
export function deleteVolume(name: string): Promise<{ name: string; deleted: boolean; files_removed: boolean }> {
  return substrateDispatch<{ name: string; deleted: boolean; files_removed: boolean }>(
    "volumedef",
    { op: "delete", name },
  );
}

// purgeVolume is DESTRUCTIVE — it removes the row AND RemoveAll's the directory
// tree (behind the server-side four-way fence). The UI gates this behind a
// type-to-confirm modal; the server-side fence is the real guard.
export function purgeVolume(name: string): Promise<{ name: string; deleted: boolean; files_removed: boolean }> {
  return substrateDispatch<{ name: string; deleted: boolean; files_removed: boolean }>(
    "volumedef",
    { op: "purge", name },
  );
}

// ---- Channel fetchers ----

export function listChannels(): Promise<ListChannelsResponse> {
  return jsonFetch<ListChannelsResponse>("/v1/_channels");
}

export function peekChannel(
  name: string,
  opts: { maxMessages?: number; fromCursor?: string } = {},
): Promise<ChannelPeekResponse> {
  const q = new URLSearchParams();
  if (opts.maxMessages !== undefined)
    q.set("max_messages", String(opts.maxMessages));
  if (opts.fromCursor) q.set("from_cursor", opts.fromCursor);
  const qs = q.toString();
  return jsonFetch<ChannelPeekResponse>(
    `/v1/_channels/${encodeURIComponent(name)}/peek${qs ? "?" + qs : ""}`,
  );
}

// A page of a workspace's own channel (RFC HL), oldest first, read by the
// workspace's id and the channel's name in it — never by its stored _ws/ name,
// which the peek above refuses. Reading moves no cursor.
export interface WorkspaceChannelPeekResponse {
  workspace_id: string;
  workspace: string;
  channel: string;
  messages: ChannelMessageItem[];
  next_cursor?: string;
}

export function peekWorkspaceChannel(
  workspaceID: string,
  channel: string,
  opts: { maxMessages?: number; fromCursor?: string } = {},
): Promise<WorkspaceChannelPeekResponse> {
  const q = new URLSearchParams();
  if (opts.maxMessages !== undefined) q.set("max_messages", String(opts.maxMessages));
  if (opts.fromCursor) q.set("from_cursor", opts.fromCursor);
  const qs = q.toString();
  return jsonFetch<WorkspaceChannelPeekResponse>(
    `/v1/_channels/_workspace/${encodeURIComponent(workspaceID)}/${encodeURIComponent(channel)}/peek${qs ? "?" + qs : ""}`,
  );
}

export function listAgentChannels(agentName: string): Promise<AgentChannelsResponse> {
  return jsonFetch<AgentChannelsResponse>(
    `/v1/agents/${encodeURIComponent(agentName)}/channels`,
  );
}

export interface ChannelPublishResponse {
  msg_id: string;
  channel: string;
  created_at: string;
  // Set only when the publish was deferred (deliver_at in the future).
  visible_at?: string;
}

// publishChannel posts a message to a channel via the admin publish
// route (handleAdminChannelPublish). `payload` is the raw JSON value
// (object / array / string / number) — REQUIRED and may not be null.
// `deliver_at` (RFC3339) defers delivery; omit for "publish now".
// Server validation: missing/null/invalid payload → 400; oversize → 413
// payload_too_large; bad deliver_at → 400 invalid_deliver_at.
export function publishChannel(
  name: string,
  body: { payload: unknown; deliver_at?: string },
): Promise<ChannelPublishResponse> {
  return jsonFetch<ChannelPublishResponse>(
    `/v1/_channels/${encodeURIComponent(name)}/publish`,
    {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body),
    },
  );
}

// ---- v0.25.0 Channel fan-out (broadcast) / fan-in (await) ----

// ChannelScope is the addressing scope shared by broadcast + await.
// "global" needs no scope_id; "user"/"agent" require one.
export type ChannelScope = "global" | "user" | "agent";

export interface BroadcastChannelsRequest {
  channels: string[];
  scope: ChannelScope;
  scope_id?: string;
  payload: unknown;
  // RFC3339; defers delivery for every channel. Omit for "publish now".
  deliver_at?: string;
}

export interface ChannelBroadcastEntry {
  channel: string;
  msg_id?: string;
  created_at?: string;
  // Set only when the publish was deferred (deliver_at in the future).
  visible_at?: string;
  // Set (and msg_id empty) when that channel's write failed after the
  // pre-flight passed — the successful publishes still stand.
  error?: string;
}

export interface BroadcastChannelsResponse {
  published: number;
  failed: number;
  results: ChannelBroadcastEntry[];
}

// broadcastChannels publishes one payload to a SET of channels (same scope,
// same payload). ATOMIC at the ACL pre-flight — one undeclared/invalid
// channel refuses the whole op (nothing is published). Server caps the set
// at 32 channels.
export function broadcastChannels(
  body: BroadcastChannelsRequest,
): Promise<BroadcastChannelsResponse> {
  return jsonFetch<BroadcastChannelsResponse>("/v1/_channels/_broadcast", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
}

export type ChannelAwaitMode = "any" | "all" | "at_least";

export interface AwaitChannelsRequest {
  channels: string[];
  scope: ChannelScope;
  scope_id?: string;
  mode?: ChannelAwaitMode; // default "any"
  n?: number; // threshold for at_least (>0)
  from_cursor?: string;
  max_messages?: number;
  wait_ms?: number; // bounded long-poll
}

export interface ChannelAwaitEntry {
  messages: ChannelMessageItem[];
  next_cursor: string;
}

export interface AwaitChannelsResponse {
  satisfied: boolean;
  timed_out: boolean;
  mode: string;
  fired: string[];
  total_messages: number;
  results: Record<string, ChannelAwaitEntry>;
}

// awaitChannels fans IN across a SET of channels: a bounded long-poll (up to
// wait_ms) that returns when the mode predicate is met (any / all / at_least
// n) or the timeout elapses. Reads are NON-committing (detection only); the
// returned cursors are not advanced. timed_out=true means the predicate was
// unmet within wait_ms — not an error.
export function awaitChannels(
  body: AwaitChannelsRequest,
): Promise<AwaitChannelsResponse> {
  return jsonFetch<AwaitChannelsResponse>("/v1/_channels/_await", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
}

// ---- v0.11.5 channel admin CRUD ----

export interface ChannelCreateRequest {
  name: string;
  description?: string;
  scope?: string;
  semantic?: string;
  default_ttl?: number;
  max_messages?: number;
  publisher?: string;
  period?: string;
  hold?: boolean;
  hooks?: Record<string, unknown[]>;
  webhooks?: ChannelWebhookBinding[];
}

export interface ChannelUpdateRequest {
  description?: string;
  default_ttl?: number;
  max_messages?: number;
  semantic?: string;
  hold?: boolean;
  // Replaces the channel's hooks; {} removes them.
  hooks?: Record<string, unknown[]>;
  // Replaces the channel's webhooks; [] removes them, absent leaves them.
  webhooks?: ChannelWebhookBinding[];
}

export interface ChannelReleaseResult {
  channel: string;
  released: string[];
  released_count: number;
  still_held: number;
}

// releaseChannel hands the oldest `count` (default 1) messages held on a
// hold: channel to its subscribers — the operator's breakpoint step.
export function releaseChannel(
  name: string,
  count?: number,
): Promise<ChannelReleaseResult> {
  return jsonFetch<ChannelReleaseResult>(
    `/v1/_channels/${encodeURIComponent(name)}/release`,
    {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(count && count > 0 ? { count } : {}),
    },
  );
}

export function createChannel(body: ChannelCreateRequest): Promise<ChannelDescriptor> {
  return jsonFetch<ChannelDescriptor>("/v1/_channels", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
}

export function updateChannel(
  name: string,
  patch: ChannelUpdateRequest,
): Promise<ChannelDescriptor> {
  return jsonFetch<ChannelDescriptor>(`/v1/_channels/${encodeURIComponent(name)}`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(patch),
  });
}

export async function deleteChannel(name: string): Promise<void> {
  const resp = await fetch(`/v1/_channels/${encodeURIComponent(name)}`, {
    method: "DELETE",
    credentials: "same-origin",
    headers: { Accept: "application/json" },
  });
  if (!resp.ok && resp.status !== 204) {
    const body = await resp.text();
    throw apiError(resp.status, resp.statusText, body);
  }
}

// ---- v0.11.5 memory admin CRUD ----

export interface MemoryEntrySetRequest {
  value: unknown;
  embed?: boolean;
  ttl_seconds?: number;
}

export interface MemoryEntrySetResponse {
  scope: string;
  scope_id: string;
  key: string;
  embedded: boolean;
  embed_warning?: string;
}

export function setMemoryEntry(
  scope: string,
  scopeID: string,
  key: string,
  body: MemoryEntrySetRequest,
): Promise<MemoryEntrySetResponse> {
  return jsonFetch<MemoryEntrySetResponse>(
    `/v1/_memory/scopes/${encodeURIComponent(scope)}/${encodeURIComponent(scopeID)}/keys/${encodeURIComponent(key)}`,
    {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body),
    },
  );
}

export async function deleteMemoryEntry(
  scope: string,
  scopeID: string,
  key: string,
): Promise<void> {
  const resp = await fetch(
    `/v1/_memory/scopes/${encodeURIComponent(scope)}/${encodeURIComponent(scopeID)}/keys/${encodeURIComponent(key)}`,
    {
      method: "DELETE",
      credentials: "same-origin",
      headers: { Accept: "application/json" },
    },
  );
  if (!resp.ok && resp.status !== 204) {
    const body = await resp.text();
    throw apiError(resp.status, resp.statusText, body);
  }
}

// ---- v0.24.0 Run execution + SSE streaming ----
//
// POST /v1/runs and POST /v1/sessions/{id}/messages return
// text/event-stream. EventSource can't POST a body or set headers, but
// the Web UI session cookie authenticates fetch() same-origin, so we read
// the body as a
// ReadableStream and parse SSE frames ourselves. This is the UI's first
// streaming reader — every other call is a one-shot jsonFetch.

export interface SSEFrame {
  event: string; // the `event:` name ("session"|"agent"|"text"|... )
  data: string; // the raw `data:` JSON string
}

export interface RunStreamHandlers {
  // onFrame receives each parsed SSE frame (comment/keepalive frames are
  // dropped before this is called). The caller parses frame.data as JSON.
  onFrame: (f: SSEFrame) => void;
  signal?: AbortSignal; // wire to an AbortController for cancel/unmount
}

// streamSSE POSTs and dispatches parsed SSE frames, resolving when the
// server closes the stream (run done/failed → EOF). It buffers decoded
// chunks, splits on the `\n\n` frame boundary, reads the `event:` +
// (possibly multiple) `data:` lines per the SSE spec, and drops
// comment-only frames (lines starting with `:` — loomcycle's keepalive).
// A non-OK initial response bounces to /login on 401, else throws with
// the body so the caller surfaces it before the first frame.
async function streamSSE(
  path: string,
  body: unknown,
  h: RunStreamHandlers,
): Promise<void> {
  const resp = await fetch(baseURL + path, {
    method: "POST",
    credentials: "same-origin",
    signal: h.signal,
    headers: { "Content-Type": "application/json", Accept: "text/event-stream" },
    body: JSON.stringify(body),
  });
  if (!resp.ok) {
    if (redirectToLoginOn401(resp.status)) {
      return new Promise<void>(() => {});
    }
    const text = await resp.text();
    throw apiError(resp.status, resp.statusText, text);
  }
  if (!resp.body) {
    throw new Error("stream response had no body");
  }
  await pumpSSE(resp.body, h.onFrame);
}

// streamRunByID RE-ATTACHES to a running (or finished) run's event stream via
// GET /v1/runs/{run_id}/stream — the operator left the interactive terminal
// and returned to the same live run. Replays from fromSeq (0 = whole run) then
// live-tails until the run terminates or the reader is aborted. Same frame
// shape as the POST /v1/runs stream, so the caller's onFrame is unchanged.
export async function streamRunByID(
  runID: string,
  fromSeq: number,
  h: RunStreamHandlers,
): Promise<void> {
  const q = fromSeq > 0 ? `?from_seq=${fromSeq}` : "";
  const resp = await fetch(
    `${baseURL}/v1/runs/${encodeURIComponent(runID)}/stream${q}`,
    {
      method: "GET",
      credentials: "same-origin",
      signal: h.signal,
      headers: { Accept: "text/event-stream" },
    },
  );
  if (!resp.ok) {
    if (redirectToLoginOn401(resp.status)) {
      return new Promise<void>(() => {});
    }
    const text = await resp.text();
    throw apiError(resp.status, resp.statusText, text);
  }
  if (!resp.body) {
    throw new Error("stream response had no body");
  }
  await pumpSSE(resp.body, h.onFrame);
}

// pumpSSE drains a text/event-stream ReadableStream, parsing frames and
// invoking onFrame for each non-comment frame. Shared by streamSSE (POST)
// and streamRunStates (GET).
async function pumpSSE(
  stream: ReadableStream<Uint8Array>,
  onFrame: (f: SSEFrame) => void,
): Promise<void> {
  const reader = stream.getReader();
  const decoder = new TextDecoder();
  let buf = "";
  const flushFrame = (raw: string) => {
    let event = "message";
    const dataLines: string[] = [];
    for (const line of raw.split("\n")) {
      // Skip blank lines and comment lines (`:`-prefixed, e.g. loomcycle's
      // keepalive) per-line, so a frame that mixes a comment with data
      // still dispatches its data.
      if (line === "" || line.startsWith(":")) continue;
      if (line.startsWith("event:")) {
        event = line.slice(6).trim();
      } else if (line.startsWith("data:")) {
        dataLines.push(line.slice(5).replace(/^ /, ""));
      }
    }
    // Pure-comment / event-only frames carry no data — nothing to dispatch.
    if (dataLines.length === 0) return;
    onFrame({ event, data: dataLines.join("\n") });
  };
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    buf += decoder.decode(value, { stream: true });
    let sep: number;
    while ((sep = buf.indexOf("\n\n")) !== -1) {
      const raw = buf.slice(0, sep);
      buf = buf.slice(sep + 2);
      if (raw.trim() !== "") flushFrame(raw);
    }
  }
  // Flush any trailing frame the server didn't terminate with \n\n.
  if (buf.trim() !== "") flushFrame(buf);
}

export interface StartRunRequest {
  agent: string; // REQUIRED — the agent name (LibraryEntry.name)
  prompt: string; // becomes one user trusted-text segment
  user_id?: string;
  agent_id?: string; // optional caller handle; else the server generates one
  session_id?: string;
  user_tier?: string;
  // omit => no host narrowing; [] => deny all; non-empty => intersection
  allowed_hosts?: string[];
  web_search_filter?: "drop" | "keep";
  tools?: string[];
  metadata?: Record<string, unknown>;
  // interactive: start a PERSISTENT run that parks for operator steering at
  // end_turn instead of terminating (the interactive terminal session mode).
  // Drive it via sendRunInput; pair with an unbounded_iterations agent for a
  // true always-on terminal. Cancel ends it.
  interactive?: boolean;
}

// startRun POSTs /v1/runs and streams events to the handlers. The prompt
// becomes a single user trusted-text segment (the agent's own system
// prompt is prepended server-side — do NOT send a system segment).
// Resolves at stream EOF.
export function startRun(req: StartRunRequest, h: RunStreamHandlers): Promise<void> {
  return streamSSE("/v1/runs", startRunBody(req), h);
}

// startRunBody is the POST /v1/runs body for req — one builder, shared by
// startRun and createConfiguredRun, so a run started now and one saved as a
// draft carry the same fields.
function startRunBody(req: StartRunRequest): Record<string, unknown> {
  const body: Record<string, unknown> = {
    agent: req.agent,
    segments: [
      { role: "user", content: [{ type: "trusted-text", text: req.prompt }] },
    ],
  };
  if (req.user_id) body.user_id = req.user_id;
  if (req.agent_id) body.agent_id = req.agent_id;
  if (req.session_id) body.session_id = req.session_id;
  if (req.user_tier) body.user_tier = req.user_tier;
  if (req.allowed_hosts !== undefined) body.allowed_hosts = req.allowed_hosts;
  if (req.web_search_filter) body.web_search_filter = req.web_search_filter;
  if (req.tools && req.tools.length > 0)
    body.tools = req.tools;
  if (req.metadata) body.metadata = req.metadata;
  if (req.interactive) body.interactive = true;
  return body;
}

// ConfiguredRun is a run created but not started (a draft), as the configured-
// run routes return it.
export interface ConfiguredRun {
  run_id: string;
  agent_id: string;
  session_id: string;
  status: "configured";
  draft: Record<string, unknown>;
}

// createConfiguredRun saves req as a DRAFT: validated exactly as startRun's
// run would be, but stored instead of run — no concurrency slot, no token
// budget — until startConfiguredRun.
export function createConfiguredRun(req: StartRunRequest): Promise<ConfiguredRun> {
  return jsonFetch<ConfiguredRun>("/v1/runs", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ ...startRunBody(req), start: false }),
  });
}

// updateConfiguredRun replaces fields of a draft (PATCH /v1/runs/{run_id}).
// `patch` uses the wire's keys; `prompt` replaces the prompt; null removes a
// field. The agent and the identity cannot be changed.
export function updateConfiguredRun(runID: string, patch: Record<string, unknown>): Promise<ConfiguredRun> {
  return jsonFetch<ConfiguredRun>(`/v1/runs/${encodeURIComponent(runID)}`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(patch),
  });
}

// deleteConfiguredRun discards a draft and its session (204).
export async function deleteConfiguredRun(runID: string): Promise<void> {
  const resp = await fetch(`${baseURL}/v1/runs/${encodeURIComponent(runID)}`, {
    method: "DELETE",
    credentials: "same-origin",
  });
  if (!resp.ok) {
    if (redirectToLoginOn401(resp.status)) return new Promise<void>(() => {});
    const text = await resp.text();
    throw apiError(resp.status, resp.statusText, text);
  }
}

// startConfiguredRun starts a draft and streams it exactly as startRun
// streams a new run. A refusal (busy / over budget) rejects before any frame
// and leaves the draft as it was.
export function startConfiguredRun(runID: string, h: RunStreamHandlers): Promise<void> {
  return streamSSE(`/v1/runs/${encodeURIComponent(runID)}/start`, {}, h);
}

// sendRunInput injects an operator "steering" instruction into an IN-FLIGHT
// run (POST /v1/runs/{run_id}/input) — appended to the live conversation at
// the loop's next iteration (and resumes a parked interactive run). 404 if no
// run is live for run_id; 429 if its input buffer is full; 422 on empty text.
export async function sendRunInput(runID: string, text: string): Promise<void> {
  const resp = await fetch(`/v1/runs/${encodeURIComponent(runID)}/input`, {
    method: "POST",
    credentials: "same-origin",
    headers: { "Content-Type": "application/json", Accept: "application/json" },
    body: JSON.stringify({ text }),
  });
  if (!resp.ok) {
    const b = await resp.text();
    throw apiError(resp.status, resp.statusText, b);
  }
}

// CompactResult mirrors the POST /v1/runs/{run_id}/compact JSON body.
export interface CompactResult {
  run_id: string;
  compacted: boolean;
  before_tokens: number;
  after_tokens: number;
  applied: string; // "live" | "marker" | "noop"
}

// compactRun summarizes a run's conversation to free context and continue from
// the summary (POST /v1/runs/{run_id}/compact). Only valid at a safe boundary
// (the agent parked awaiting input, or a terminal run) — the server returns 409
// mid-turn.
export async function compactRun(runID: string): Promise<CompactResult> {
  const resp = await fetch(`/v1/runs/${encodeURIComponent(runID)}/compact`, {
    method: "POST",
    credentials: "same-origin",
    headers: { "Content-Type": "application/json", Accept: "application/json" },
    body: JSON.stringify({}),
  });
  if (!resp.ok) {
    const b = await resp.text();
    throw apiError(resp.status, resp.statusText, b);
  }
  return resp.json() as Promise<CompactResult>;
}

// continueSession appends a new turn to an existing session
// (POST /v1/sessions/{id}/messages — same SSE stream shape as /v1/runs).
// A 409 session_busy surfaces via the thrown error before the first frame.
export function continueSession(
  sessionId: string,
  prompt: string,
  h: RunStreamHandlers,
  opts?: {
    user_tier?: string;
    allowed_hosts?: string[];
    web_search_filter?: "drop" | "keep";
  },
): Promise<void> {
  const body: Record<string, unknown> = {
    segments: [
      { role: "user", content: [{ type: "trusted-text", text: prompt }] },
    ],
  };
  if (opts?.user_tier) body.user_tier = opts.user_tier;
  if (opts?.allowed_hosts !== undefined) body.allowed_hosts = opts.allowed_hosts;
  if (opts?.web_search_filter) body.web_search_filter = opts.web_search_filter;
  return streamSSE(
    `/v1/sessions/${encodeURIComponent(sessionId)}/messages`,
    body,
    h,
  );
}

// sseEventToTranscript wraps a bare providers.Event (parsed from a run
// SSE frame's data) into the persisted TranscriptEvent envelope the
// existing TerminalTranscript / EventCard renderers consume — so the
// live stream renders through the exact same components as the persisted
// transcript. seq is a monotonic client counter; ts_ns is best-effort
// client time (the live stream carries no server seq/ts).
export function sseEventToTranscript(
  seq: number,
  ev: EventPayload,
): TranscriptEvent {
  return {
    seq,
    run_id: "",
    ts_ns: Date.now() * 1_000_000,
    type: ev.type,
    event: ev,
  };
}

// userEchoTranscript builds a CLIENT-ONLY transcript entry echoing the
// operator's own message (initial prompt, steer, or continuation) into
// the live terminal. The persisted `user_input` event is filtered from
// the live SSE tail (run_stream.go nonStreamableEventTypes), so without
// this the operator never sees what they typed. type "user_echo" renders
// as `❯ {text}` (TerminalTranscript) — distinct from the agent's text and
// from a drained `steer` frame. Never sent to the server.
export function userEchoTranscript(seq: number, text: string): TranscriptEvent {
  return {
    seq,
    run_id: "",
    ts_ns: Date.now() * 1_000_000,
    type: "user_echo",
    event: { type: "user_echo", text },
  };
}

// ─── RFC AQ / RFC L — the Presets and Tokens pages: embedded presets + operator tokens

export interface PresetUnit {
  name: string;
  kind: string; // "preset" | "bundle"
  description: string;
}

// listPresets / showPreset / getEnvTemplate mirror the `loomcycle presets` /
// `env-template` CLI over HTTP (admin-gated) — the embedded config base, viewable
// on a no-shell deployment.
export function listPresets(): Promise<{ units: PresetUnit[] }> {
  return jsonFetch<{ units: PresetUnit[] }>("/v1/_presets");
}

export function showPreset(name: string): Promise<{ name: string; yaml: string }> {
  return jsonFetch<{ name: string; yaml: string }>(`/v1/_presets/${encodeURIComponent(name)}`);
}

export function getEnvTemplate(): Promise<{ env: string }> {
  return jsonFetch<{ env: string }>("/v1/_env_template");
}

// Operator/tenant token management (RFC L). POST /v1/_operatortokendef dispatches
// by `op`. A refused op returns 422 {code:"tool_refused", error, tool}; the
// helper surfaces the human-readable `error`.
// One row per (tenant, name): a per-user ("u-") name repeats across tenants.
export interface OperatorTokenNameSummary {
  name: string;
  tenant_id: string;
  subject: string;
  token_count: number;
  has_current: boolean;
  // The newest live token's def_id; absent when none is live. Rotate and
  // retire target it: the server refuses a per-user name, which is not unique
  // across tenants.
  current_def_id?: string;
  last_updated: string;
}

export interface OperatorTokenCreateResult {
  def_id: string;
  name: string;
  tenant_id: string;
  subject: string;
  allowed_scopes: string[];
  created_at: string;
  token: string; // plaintext — shown ONCE, never retrievable again
  token_suffix: string;
  warning: string;
  retired: boolean;
}

async function postOperatorToken<T>(input: Record<string, unknown>): Promise<T> {
  const resp = await fetch(baseURL + "/v1/_operatortokendef", {
    method: "POST",
    credentials: "same-origin",
    headers: { "Content-Type": "application/json", Accept: "application/json" },
    body: JSON.stringify(input),
  });
  if (!resp.ok) {
    if (redirectToLoginOn401(resp.status)) return new Promise<T>(() => {});
    throw apiError(resp.status, resp.statusText, await resp.text(), { serverMessage: true });
  }
  return resp.json() as Promise<T>;
}

// listOperatorTokens returns one summary per (tenant, token name) (no secrets).
export function listOperatorTokens(): Promise<{ names: OperatorTokenNameSummary[] }> {
  return jsonFetch<{ names: OperatorTokenNameSummary[] }>("/v1/_operatortokendef/names");
}

export function mintOperatorToken(req: {
  name: string;
  tenant_id: string;
  subject?: string;
  scopes?: string[];
  // Only with scopes exactly ["workers:attach"]: the worker serves every tenant.
  worker_shared?: boolean;
}): Promise<OperatorTokenCreateResult> {
  return postOperatorToken<OperatorTokenCreateResult>({ op: "create", ...req });
}

// rotateOperatorToken and retireOperatorToken act on one token by def_id, never
// by name: a per-user name is not unique across tenants, so the server refuses
// it, and acting by name could reach another tenant's token.
export function rotateOperatorToken(defId: string, graceSeconds?: number): Promise<OperatorTokenCreateResult> {
  const input: Record<string, unknown> = { op: "rotate", def_id: defId };
  if (graceSeconds && graceSeconds > 0) input.grace_seconds = graceSeconds;
  return postOperatorToken<OperatorTokenCreateResult>(input);
}

export function retireOperatorToken(
  defId: string,
): Promise<{ def_id: string; name: string; retired: boolean }> {
  return postOperatorToken<{ def_id: string; name: string; retired: boolean }>({ op: "retire", def_id: defId });
}

// The RFC L closed scope catalog — the token-mint form's scope choices.
// Scopes the Web UI is allowed to MINT. `substrate:admin` is deliberately
// EXCLUDED: minting a global admin token trips the runtime's no-lockout
// migration gate (legacyFallbackDisabled), which disables the
// LOOMCYCLE_AUTH_TOKEN login — and the UI mint loses the show-once secret in
// the resulting logout, locking the operator out entirely. Admin tokens must
// be created from the CLI (`loomcycle operator-token create --scopes
// substrate:admin …`), which prints the new token so access is never lost.
export const TOKEN_SCOPES = [
  "substrate:tenant",
  // RFC BX P2b: the ISOLATED-MEMBER scope. A substrate:user token operates only
  // in its own user-scope (+ its own agents) — no tenant-shared data, no other
  // users, no operator plane. It became a valid catalog scope in P2b; P2c adds
  // it to the mint dropdown. (Delegated per-user minting derives it from the
  // user's access_mode automatically — see the Users console — but it's offered
  // here too for the manual operator-token form.)
  "substrate:user",
  "runs:create",
  "runs:read",
  "channel:publish",
  "channel:read",
  // RFC AX: grants the run the operator's HOST provider API key. Tenant-implied
  // (substrate:tenant already covers it), so it only matters on a GRANULAR token
  // when the deployment sets LOOMCYCLE_OPERATOR_KEY_RESTRICTION — OMIT it there to
  // force that tenant to bring its own key (an RFC AR CredentialDef). Inert when
  // the gate is off.
  "providers:operator-key",
  // The raw model endpoints (the LLM gateway and the OpenAI-compatible shims).
  // Tenant-implied, and a non-isolated member has them anyway, so it only
  // matters on an ISOLATED user's token: grant it there to let that user call
  // a model directly.
  "llm:gateway",
  // A Prometheus scraper's credential: GET /metrics and nothing else. The
  // runtime refuses it beside any other scope, so tick it alone.
  "metrics:read",
  // A workspace worker's credential (RFC GW): it attaches a worker and reaches
  // no API surface. Alone, like metrics:read. The worker serves the token's
  // tenant, or every tenant when minted shared (WORKER_SHARED_SCOPE below).
  "workers:attach",
] as const;

// The scope whose token may be minted shared (worker_shared): a workspace
// worker serving every tenant. The Tokens page is admin-only, and the runtime
// refuses the flag from anyone else.
export const WORKER_SHARED_SCOPE = "workers:attach";

// ---- Routing view (GET /v1/_routing) ----
// For each user_tier × tier, the ordered provider/model cascade a consumer
// resolves to right now. The admin view additionally carries live availability
// per candidate + an active-providers header; a substrate:tenant view is the
// config cascade only (availability/infra fields are absent — the API omits
// them, so the UI keys rendering off their presence, not `admin`).
export interface RoutingCandidate {
  provider: string;
  model: string;
  primary: boolean; // configured top of the cascade
  // Admin-only live-availability fields (undefined in a tenant view).
  available?: boolean;
  selected?: boolean; // first AVAILABLE — what runs now
  stalled?: boolean;
  rate_limited?: boolean;
  reachable?: boolean;
}

export interface RoutingTier {
  tier: string; // low / middle / high
  cascade: RoutingCandidate[];
  // Why runs on this tier are refused now, whatever is available.
  problem?: string;
}

export interface RoutingUserTier {
  name: string; // "" in library-mode (no user_tiers configured)
  tiers: RoutingTier[];
}

export interface RoutingProvider {
  provider: string;
  reachable: boolean;
  excluded: boolean;
  last_error?: string;
  // How the provider authenticates when it is not a key, e.g.
  // "aws_sigv4 (eu-central-1)". Admin only.
  auth?: string;
}

export interface RoutingResponse {
  generated_at: string;
  admin: boolean;
  providers?: RoutingProvider[]; // admin-only
  user_tiers: RoutingUserTier[];
  /**
   * RFC AX: true when the operator-key gate is ON and this (non-admin) tenant's
   * cascade has been filtered to providers it can key itself (needs no operator
   * key, or has an own CredentialDef). The UI shows a bring-your-own-key note.
   */
  operator_key_restricted?: boolean;
  /**
   * RFC BB: the web-search provider cascade — a single flat list (search has no
   * tier/model dimension), each with keyability + live availability. Omitted
   * when no search providers are configured.
   */
  search?: SearchRoutingProvider[];
  /** The memory embedder and its observed health. Omitted when none is configured. */
  embedder?: RoutingEmbedder;
  /** The decision models a caller may name. Omitted when none are configured. */
  decision?: RoutingDecision;
  /** The generation profiles. Omitted when nothing generates media. */
  media?: RoutingMedia;
}

// RoutingEmbedder is the memory embedder. Its state is what its calls did since
// boot, not a probe: "untried" means nothing has been embedded yet, so nobody
// knows whether it works.
export interface RoutingEmbedder {
  state: "untried" | "ok" | "failing";
  provider?: string;
  model?: string;
  alias?: string; // the models: alias memory.embedder names
  dimension?: number; // absent until the embedder has learned it
  calls: number;
  failures: number;
  last_failure_kind?: string;
  last_ok_unix?: number;
  last_failure_unix?: number;
}

// RoutingDecision is the decision block: the default and each allowed model.
export interface RoutingDecision {
  default: string;
  models: RoutingDecisionModel[];
}

// RoutingDecisionModel carries its provider's probe: reachable, and whether the
// provider lists the model (for Ollama, that it is pulled). All three state
// fields are absent when the provider was never probed; listed is also absent
// while the provider is unreachable.
export interface RoutingDecisionModel {
  name: string; // what a caller names: an alias or a model name
  provider: string;
  model: string;
  default?: boolean;
  available?: boolean;
  reachable?: boolean;
  listed?: boolean;
}

// RoutingMedia is the media block's profiles.
export interface RoutingMedia {
  profiles: RoutingMediaProfile[];
}

// RoutingMediaProfile carries its provider's probe. Both state fields are absent
// when the provider was never probed; listed is also absent when there is no
// model list to read. An unlisted model is still called, so listed is a hint.
export interface RoutingMediaProfile {
  name: string; // what a Media call names
  makes: string; // picture | vector | sound | music
  default?: boolean; // what a call that names only makes gets
  provider: string;
  model: string;
  reachable?: boolean;
  listed?: boolean;
  problem?: string; // why a call to it is refused now
}

// SearchRoutingProvider is one entry in the RFC BB search cascade: the ordered
// web-search providers, each with whether this caller can key it + its live
// availability. Rendered by field presence, like the LLM cascade.
export interface SearchRoutingProvider {
  provider: string;
  primary: boolean; // first in the (post-filter) cascade
  keyable?: boolean; // this caller has a usable key (operator/own-cred/keyless)
  available?: boolean; // keyable AND not in a failure cooldown
  selected?: boolean; // the first available provider — what runs now
  reachable?: boolean; // not in a cooldown, regardless of key
  last_error?: string; // admin-only
}

// tenant is an admin's choice; anyone else gets their own whatever they name.
export function getRouting(tenant?: string): Promise<RoutingResponse> {
  return jsonFetch<RoutingResponse>(withTenant("/v1/_routing", tenant));
}

// ---- Lanes view (GET /v1/_concurrency/stats) ----
// Mirrors concurrencyStatsResponse in internal/api/http/concurrency_handlers.go.
// Every omitempty field there is optional here: `providers` is absent when no
// provider caps anything, `lanes` / `models_in_flight` when a provider caps only
// the other one. Admin-only (the /v1/_* catch-all).
export interface ConcurrencyStatsResponse {
  active: number; // runs holding a run slot
  queued: number; // runs waiting for one
  // Runs that gave their slot back while they wait for a provider lane (these
  // count against the queue bound with `queued`) or for a person (these do
  // not). Absent when none.
  lent?: number;
  per_user?: Record<string, number>; // only when the per-user cap is set
  providers?: Record<string, ProviderGateStat>;
}

export interface ProviderGateStat {
  active: number; // the CHAT lane's calls in flight
  queued: number; // the CHAT lane's calls waiting
  lanes?: Record<string, LaneStat>; // by model kind: chat / decision / embedder
  // Calls admitted per model identity (an Ollama identity carries its context
  // size, e.g. "qwen3.6:latest@65536"). The number of KEYS is the models
  // computing; a value counts calls still queued in their lane too.
  models_in_flight?: Record<string, number>;
  model_waiters?: number; // calls waiting for their model to be admitted
}

export interface LaneStat {
  max_concurrent: number;
  active: number;
  reserved: number; // idle slots held for the run that last used them
  queued: number;
  queued_background: number; // of `queued`, the maintenance work
  grants: number; // calls admitted since the lane was built
  preemptions: number; // held slots given up to a waiter
  // Of `queued`, the calls held back by their model's own cap in the lane
  // (model_caps): they wait even while a slot is free. Optional: a server
  // older than model_caps does not send it.
  blocked_on_model?: number;
}

export type ConcurrencyStatsResult =
  | { ok: true; data: ConcurrencyStatsResponse }
  | { ok: false; status: number; body: any };

// 403 (not an admin) and 503 (no semaphore wired) are expected answers the view
// renders as states, so they come back as values rather than thrown errors.
export function getConcurrencyStats(): Promise<ConcurrencyStatsResult> {
  return jsonFetchAllowing<ConcurrencyStatsResponse>("/v1/_concurrency/stats", [403, 503]);
}

// ---- Tenant ontology (GET/POST /v1/_ontology) ----
// The entity types the memory tier extracts against: a base seed every tenant
// gets, optionally layered with types this tenant defines in a document. The
// tenant layer is INERT until an operator confirms it, and this is the surface
// that shows that state and flips it.
//
// `terms` and `effective` are both reported because the difference between them
// IS the gate: while draft, `terms` is what the operator wrote and `effective`
// shows it isn't applied. The layering is computed server-side so this client
// can't drift from what a run actually receives.
export interface OntologyTerm {
  name: string;
  fields?: string[];
  source: "base" | "tenant";
  /**
   * The name of the type this one subclasses, absent for a root. Comes from the
   * document's chunk tree: a child chunk is a subclass of its parent.
   */
  parent?: string;
  /**
   * Field names this type gets from its ancestors, nearest ancestor last. Kept
   * apart from `fields` so the panel can show what the operator actually declared
   * rather than claiming they wrote the inherited ones.
   */
  inherited?: string[];
  /**
   * An advisory about the NAME itself (spaces, capitals, odd characters). The type is
   * fully in force regardless — names are never rewritten, because a name is part of a
   * stored fact's key and normalising one would split the type in half.
   */
  name_issue?: string;
  // RFC FO — typed classes. Absent for a section-less document.
  /** The declared fields with their types and flags (same names as `fields`). */
  field_specs?: OntologyFieldSpec[];
  /** Typed fields inherited from ancestors (mirrors `inherited`). */
  inherited_specs?: OntologyFieldSpec[];
  /** Governs documents.type; never reaches an agent's prompt. */
  document_class?: boolean;
  /** Bare `@identity`: the title is the identity (declared / inherited). */
  title_identity?: boolean;
  inherited_title_identity?: boolean;
  /** Bare `@norm`: a norm class, other documents are measured against it (declared / inherited). */
  norm?: boolean;
  inherited_norm?: boolean;
  identifier_pattern?: string;
  title_pattern?: string;
  anchor_grammar?: string;
  citation_grammar?: string;
  /** Pattern over chunk titles marking a document's definitions passages. */
  definitions?: string;
  exclude?: string[];
  renamed_from?: string;
  /** Class directives taken from the nearest declaring ancestor. */
  inherited_directives?: Record<string, string>;
  /** Advisories about this class's declarations; the class stays in force. */
  issues?: string[];
  /** "retired" (RFC GQ): kept for reads, offered for no new write; absent when live. */
  entry_status?: "retired";
  /** The entry carries @locked (RFC GQ P2.3): it cannot be renamed, moved, retired or deleted. */
  locked?: boolean;
}

/** One typed field of a class (RFC FO). */
export interface OntologyFieldSpec {
  name: string;
  type: "text" | "number" | "date" | "enum" | "concept" | "ref" | "anchor";
  enum?: string[];
  /** The scheme a concept field draws from, or the class a ref points at. */
  range?: string;
  required?: boolean;
  unique?: boolean;
  identity?: boolean;
  issue?: string;
}

/** A named anchor/citation grammar; one with an `issue` is disabled. */
export interface OntologyGrammar {
  name: string;
  class?: string;
  patterns?: string[];
  resolve?: string;
  /** The `scope:` lines: a heading they match prefixes every part inside it. */
  scopes?: OntologyGrammarRule[];
  /** The `anchor:` lines: they key a part by its heading within its scope. */
  anchors?: OntologyGrammarRule[];
  issue?: string;
}

/** One `scope:` or `anchor:` line: `<pattern> => <template> | <template> …`. */
export interface OntologyGrammarRule {
  pattern: string;
  templates: string[];
}

/** An entity present in the ontology document but NOT in force (RFC CA). */
export interface OntologyProposal {
  chunk_id: string;
  name: string;
  /** The name of the nearest in-force ancestor — where it would attach if accepted. */
  parent?: string;
  fields?: string[];
  status: "proposed" | "rejected";
  /** The proposal's own text; for a curator's proposal, its evidence. */
  body?: string;
  /** "relations" for a proposed relation kind; absent for an entity type (RFC FO). */
  section?: string;
  /** Set on a proposal of a WHOLE scheme (RFC GM P3.1): what accepting puts in force. */
  scheme?: ProposedSchemeView;
  /** Set on a proposal to change or retire an entry in force (RFC GQ P4.1). */
  change?: ProposedChange;
  /** Set on a class or relation add filed with structured data (RFC GQ P6.3). */
  entry?: ProposedEntry;
}

/** A class or relation add proposal's structured data (RFC GQ P6.3): nothing in it is
 *  in force until an operator accepts it. */
export interface ProposedEntry {
  /** "class", "relation" or "instance" (RFC GQ P7.9). */
  kind: string;
  /** The signal it answers: undeclared_type, undeclared_kind or invalid_ends for a class
   *  or relation; recurring_subject for an instance. */
  signal?: string;
  meaning?: string;
  directives?: { name: string; value?: string }[];
  /** Up to five quotes, each checked to occur in its chunk of the tenant scope. */
  evidence?: { chunk_id: string; part?: string; quote: string }[];
  /** The plan as filed: risk, and the tenant-scope rows that would become declared. */
  plan?: { fingerprint: string; risk: string; would_declare?: Record<string, number> };
  /** The run that filed it; absent for an off-run caller. */
  filed_by?: { agent?: string; run_id: string };
}

/** One row a signal's type was found on, in the tenant scope. */
export interface SignalSample {
  chunk_id?: string;
  document_id: string;
}

export interface UndeclaredTypeSignal {
  type: string;
  /** document, chunk or fact. */
  population: string;
  n: number;
  tenant_scope: number;
  other_scopes: number;
  documents: number;
  sample: SignalSample[];
  /** "", "proposed" or "rejected": a proposal of this name in the ontology document. */
  proposal: string;
}

export interface UndeclaredKindSignal {
  kind: string;
  n: number;
  by_status: Record<string, number>;
  tenant_scope: number;
  other_scopes: number;
  ends: { from: string; to: string; n: number }[];
  sample: string[];
  proposal: string;
}

/** GET /v1/_ontology `signals` (RFC GQ P6.8): Document op=ontology_signals for the
 *  tenant. Names only user and agent scopes use are counted under `private`, not
 *  listed. Absent for a member. */
export interface OntologySignals {
  ontology: { document_id: string; confirmed: boolean; fingerprint: string };
  /** False when a user or agent scope was not counted: the counts are then a floor. */
  complete: boolean;
  scopes_counted: number;
  scopes_skipped: number;
  undeclared_types: UndeclaredTypeSignal[];
  undeclared_kinds: UndeclaredKindSignal[];
  invalid_ends: {
    kind: string;
    from: string;
    to: string;
    n: number;
    domain: string[];
    range: string[];
    sample: string[];
  }[];
  /** The lists not whole: cut at the limit or at the store's row cap. */
  truncated: string[];
  private: { types: number; type_rows: number; kinds: number; kind_statements: number; ends: number };
  /** The four maintain signals (RFC GQ P7.7/P7.8): present only on GET ?signals=all
   *  (getOntologyMaintainSignals). Ids, names and counts; never a title or a value. */
  recurring_subjects?: RecurringSubjectsSignal;
  undeclared_fields?: UndeclaredFieldsSignal;
  near_duplicates?: NearDuplicatesSignal;
  unused_entries?: UnusedEntriesSignal;
}

/** Tenant-scope subjects of an instanced class that many documents point at and no
 *  instance stands for: candidates for an instance. */
export interface RecurringSubjectsSignal {
  subjects: {
    document_id: string;
    root_chunk_id: string;
    /** The class in force the subject is typed with. */
    class: string;
    /** Distinct other documents pointing at it, and their statements. */
    documents: number;
    statements: number;
  }[];
  truncated: boolean;
}

/** Per class, the fields its tenant-scope chunks carry that it does not declare. */
export interface UndeclaredFieldsSignal {
  /** False when the budget ran out before every class was scanned. */
  complete: boolean;
  classes_scanned: number;
  classes: {
    chunk_id: string;
    class: string;
    rows: number;
    sampled: number;
    /** type is the inferred one: text, number or date. */
    fields: { name: string; type: string; chunks: number; documents: number }[];
  }[];
  truncated: boolean;
}

/** One side of a near-duplicate class pair. */
export interface NearDuplicateClass {
  chunk_id: string;
  class: string;
  rows: number;
  /** What a plan of its retirement counts in every scope (0 when incomplete). */
  dependents: number;
}

/** Entries that look like one thing declared twice. */
export interface NearDuplicatesSignal {
  complete: boolean;
  classes: {
    retire: NearDuplicateClass;
    merge_into: NearDuplicateClass;
    /** name or alt. */
    match: string;
    field_overlap: number;
    identity_collisions: number;
  }[];
  relations: { a: string; b: string; match: string }[];
  instances: { a: string; b: string; match: string }[];
  truncated: boolean;
}

/** Old entries a plan of their retirement finds nothing resting on. */
export interface UnusedEntriesSignal {
  /** False when a count was incomplete: entries is then empty by design. */
  complete: boolean;
  checked: number;
  entries: { chunk_id: string; kind: string; age_days: number }[];
  truncated: boolean;
}

/** What a change or retire proposal would do to the entry it names (RFC GQ P4.1). */
export interface ProposedChange {
  op: "edit" | "retire";
  /** The entry's chunk id, its name as filed, its section and kind. */
  target: string;
  target_name: string;
  section: string;
  kind: string;
  name?: string;
  parent?: string;
  parent_name?: string;
  meaning?: string;
  /** When true, directives is the entry's complete new directive set. */
  sets_directives?: boolean;
  directives?: { name: string; value?: string }[];
  /** A class edit's fields to append (RFC GQ P7.9): type text, number or date. */
  add_fields?: { name: string; type: string }[];
  /** A class retire's survivor (RFC GQ P7.9): its chunk id and name as filed. */
  merge_into?: string;
  merge_into_name?: string;
  /** The maintain signal it answers: undeclared_field, near_duplicate or unused. */
  signal?: string;
  /** Up to five quotes, each checked to occur in its chunk of the tenant scope. */
  evidence?: { chunk_id: string; part?: string; quote: string }[];
  /** The run that filed it; absent for an off-run caller. */
  filed_by?: { agent?: string; run_id: string };
}

/** A whole-scheme proposal's header and concept outline. */
export interface ProposedSchemeView {
  header: {
    domain?: string;
    projects?: string[];
    origin?: string;
    source?: string;
    version?: string;
  };
  concepts: number;
  /** Each concept by name, with its level below the scheme (1 = top) and the
   *  directives accepting writes for it. */
  outline?: ProposedSchemeConcept[];
}

/** One concept of a whole-scheme proposal, as accepting would put it in force. */
export interface ProposedSchemeConcept {
  name: string;
  level: number;
  notation?: string;
  alt?: string[];
  exact_match?: string;
}

/** One qualifier a relation statement may carry; empty values = any value. */
export interface RelationQualifier {
  name: string;
  values?: string[];
}

/** One concept of a scheme (RFC FO P1c). */
export interface OntologyConcept {
  scheme: string;
  name: string;
  path: string[];
  parent?: string;
  rank?: number;
  notation?: string;
  alt?: string[];
  exact_match?: string;
  /** A file-plan concept's policy — shown, not enforced yet. */
  retention?: string;
  acl?: string;
  /** The concept's identity across scopes: `<scheme>/<path>`. */
  tag: string;
  meaning?: string;
  chunk_id?: string;
  issues?: string[];
  /** "retired" (RFC GQ): kept for reads, offered for no new write; absent when live. */
  entry_status?: "retired";
  /** The entry carries @locked (RFC GQ P2.3): it cannot be renamed, moved, retired or deleted. */
  locked?: boolean;
}

/** One concept scheme (RFC FO P1c). */
export interface OntologyScheme {
  name: string;
  ordered?: boolean;
  render?: boolean;
  meaning?: string;
  concepts?: OntologyConcept[];
  /** RFC GM P1.5: a scheme cut at 500 concepts carries how many it has and the
   *  `after` to read on from (getOntologySchemeConcepts); both absent when whole. */
  concepts_total?: number;
  concepts_next?: string;
  chunk_id?: string;
  issues?: string[];
  /** "retired" (RFC GQ): kept for reads, offered for no new write; absent when live. */
  entry_status?: "retired";
  /** The entry carries @locked (RFC GQ P2.3): it cannot be renamed, moved, retired or deleted. */
  locked?: boolean;
  /** RFC GM P1.5: the id of the scheme document holding the concepts; absent when
   *  they are inline under the entry in the ontology document. */
  document?: string;
  /** RFC HU P4: the lens the scheme arranges documents in (@lens); absent = raw. */
  lens?: string;
}

/** One page of a scheme's concepts (GET /v1/_ontology/schemes/concepts, RFC GM P1.5). */
export interface OntologySchemeConceptsPage {
  scheme: string;
  document_id: string;
  /** What the ontology declares now; absent on a partial read (then not compared). */
  content_version?: string;
  total: number;
  concepts: OntologyConcept[];
  /** The `after` of the next page; absent on the last. */
  next?: string;
}

/**
 * Read one page of a scheme's concepts after the concept `after` (a chunk id: the
 * scheme's concepts_next, or a page's next). A refusal throws an ApiError with the
 * server's code: invalid_limit (400), scheme_not_found (404), cursor_stale (409: page
 * again from the start), ontology_unavailable (503).
 */
export function getOntologySchemeConcepts(
  scheme: string,
  after?: string,
  limit?: number,
): Promise<OntologySchemeConceptsPage> {
  const q = new URLSearchParams({ scheme });
  if (after) q.set("after", after);
  if (limit !== undefined) q.set("limit", String(limit));
  return jsonFetch<OntologySchemeConceptsPage>(`/v1/_ontology/schemes/concepts?${q.toString()}`);
}

/** The scheme a tree level belongs to, with its totals (RFC HU P1). */
export interface OntologySchemeTreeScheme {
  name: string;
  chunk_id?: string;
  domain?: string;
  /** adopted, declared or generated; absent when the scheme does not say. */
  origin?: string;
  retired?: boolean;
  /** The documents under any concept of the scheme, each once. */
  members: number;
  /** The documents of the classes the scheme arranges under none of its concepts. */
  unplaced: number;
}

/** A concept of a scheme tree, with its counts. */
export interface OntologySchemeTreeNode {
  chunk_id?: string;
  tag: string;
  name: string;
  /** The documents at the node or under it, each once. */
  members: number;
  /** The documents placed on the node itself. */
  direct_members: number;
  has_children?: boolean;
  retired?: boolean;
}

/** A document placed on a scheme tree node. */
export interface OntologySchemeTreeDocument {
  document_id: string;
  title: string;
  type?: string;
  path?: string;
  brief?: string;
  placement?: { status: string; method: string; confidence?: number };
  /** The tags of the scheme's other concepts the document is placed on. */
  also?: string[];
}

/** One level of a scheme as a document tree (GET /v1/_ontology/schemes/tree). */
export interface OntologySchemeTreeResult {
  tenant: string;
  scheme: OntologySchemeTreeScheme;
  /** The level listed; absent at the scheme's top. */
  node?: OntologySchemeTreeNode;
  children: OntologySchemeTreeNode[];
  documents: OntologySchemeTreeDocument[];
  next_cursor?: string;
}

/**
 * Read one level of a scheme as a document tree (RFC HU P1): the node's narrower
 * concepts with their member counts, and one page of the documents placed on the node
 * itself. `node` is a concept's chunk id or tag; omitted, the scheme's top. Writes
 * nothing. A refusal throws an ApiError with the server's code: invalid_scheme,
 * invalid_limit (400), forbidden (403), scheme_not_found, node_not_found (404).
 */
export function getOntologySchemeTree(
  scheme: string,
  opts?: { node?: string; after?: string; limit?: number; includeProposed?: boolean },
): Promise<OntologySchemeTreeResult> {
  const q = new URLSearchParams({ scheme });
  if (opts?.node) q.set("node", opts.node);
  if (opts?.after) q.set("after", opts.after);
  if (opts?.limit !== undefined) q.set("limit", String(opts.limit));
  if (opts?.includeProposed) q.set("include_proposed", "true");
  return jsonFetch<OntologySchemeTreeResult>(`/v1/_ontology/schemes/tree?${q.toString()}`);
}

/** One change to a document's placements in a scheme (RFC HU P3): add, remove, or
 *  both (a move). A concept is its chunk id or its tag. */
export interface OntologyPlacementChange {
  document_id: string;
  add?: string;
  remove?: string;
}

/** What came of one placements change. */
export interface OntologyPlacementOutcome {
  index: number;
  document_id: string;
  add?: string;
  remove?: string;
  outcome: "added" | "accepted" | "proposed" | "moved" | "removed" | "rejected" | "exists" | "absent" | "refused";
  reason?: string;
  detail?: string;
  add_outcome?: string;
  remove_outcome?: string;
  statement_id?: string;
}

/** The answer of POST /v1/_ontology/placements. Never a title. */
export interface OntologyPlacementsResult {
  tenant: string;
  scheme: string;
  dry_run: boolean;
  results: OntologyPlacementOutcome[];
  counts: Record<string, number>;
}

/**
 * Add, remove and move documents' placements under the concepts of one scheme, at
 * most 500 changes a call (RFC HU P3). Each change is made or refused on its own;
 * dryRun answers the same outcomes and writes nothing. An operator's only.
 */
export function ontologyPlacements(
  scheme: string,
  changes: OntologyPlacementChange[],
  dryRun?: boolean,
): Promise<OntologyPlacementsResult> {
  const body: Record<string, unknown> = { scheme, changes };
  if (dryRun) body.dry_run = true;
  return postJSON<OntologyPlacementsResult>("/v1/_ontology/placements", JSON.stringify(body));
}

/**
 * Rename an ontology entry (its chunk's title), with the fingerprint of a plan of
 * {op: rename}: an entry something rests on needs one, and a refusal (409
 * plan_required / plan_stale) is thrown with its code. A concept's rename starts the
 * re-tag job, which moves its tags.
 */
export async function renameOntologyEntry(chunkId: string, name: string, planFingerprint: string): Promise<void> {
  const chunk = await documentGetChunk(chunkId, "tenant");
  await substratePost("/v1/_document", {
    op: "update_chunk",
    id: chunkId,
    revision: chunk.revision,
    scope: "tenant",
    title: name,
    plan_fingerprint: planFingerprint,
  });
}

/**
 * Move an ontology entry under another parent (move_chunk), with the fingerprint of a
 * plan of {op: move}. A concept moves within its own document; the top of a scheme
 * whose concepts are in a scheme document is that document's root chunk
 * (schemeTopChunk).
 */
export async function moveOntologyEntry(chunkId: string, newParentId: string, planFingerprint: string): Promise<void> {
  await substratePost("/v1/_document", {
    op: "move_chunk",
    id: chunkId,
    new_parent_id: newParentId,
    scope: "tenant",
    plan_fingerprint: planFingerprint,
  });
}

/**
 * Merge concept A into concept B of the same scheme (RFC HU P3): update_chunk on A
 * with merge_into and the fingerprint of a plan of {op: merge, entry: A, into: B},
 * and nothing else. The concept_merge job moves A's narrower concepts under B,
 * re-points A's placements and tags to B, and leaves A retired.
 */
export async function mergeOntologyConcept(chunkId: string, intoId: string, planFingerprint: string): Promise<void> {
  await substratePost("/v1/_document", {
    op: "update_chunk",
    id: chunkId,
    scope: "tenant",
    merge_into: intoId,
    plan_fingerprint: planFingerprint,
  });
}

/**
 * The chunk a scheme's top concepts sit under: the scheme entry when its concepts
 * are inline, else the root chunk of its scheme document (RFC GM P1.5), which stands
 * for the scheme there.
 */
export async function schemeTopChunk(scheme: { chunk_id?: string; document?: string }): Promise<string> {
  if (!scheme.document) return scheme.chunk_id ?? "";
  const doc = await substratePost<{ root_chunk_id?: string }>("/v1/_document", {
    op: "get_document",
    id: scheme.document,
    scope: "tenant",
  });
  return doc.root_chunk_id ?? "";
}

/**
 * Add a concept under parentChunkId (a concept, or a scheme's top chunk): a new chunk
 * of the parent's document titled with the name. Nothing rests on a new entry, so it
 * needs no plan. Returns the new concept's chunk id.
 */
export async function addOntologyConcept(parentChunkId: string, name: string): Promise<string> {
  const parent = await documentGetChunk(parentChunkId, "tenant");
  const made = await substratePost<{ id?: string; chunk_id?: string }>("/v1/_document", {
    op: "create_chunk",
    document_id: parent.document_id,
    parent_id: parentChunkId,
    title: name,
    scope: "tenant",
  });
  return made.id ?? made.chunk_id ?? "";
}

/** A recurring group of a concept's direct members: a candidate narrower concept. */
export interface OntologySplitGroup {
  key: string;
  name: string;
  terms: string[];
  members: number;
  documents: { document_id: string; title: string }[];
}

/** One concept clustered by node_stats mode split. */
export interface OntologySplitNode {
  node_id: string;
  name: string;
  tag: string;
  groups: OntologySplitGroup[];
}

/**
 * The recurring groups of one scheme's concepts' direct members (node_stats mode
 * split, writing nothing): candidate new concepts for a split. `note` says why no
 * clustering ran (no vectors kept).
 */
export async function ontologySplitGroups(scheme: string): Promise<{ splits: OntologySplitNode[]; note?: string }> {
  const res = await substratePost<{ splits?: OntologySplitNode[] | null; note?: string }>("/v1/_document", {
    op: "node_stats",
    mode: "split",
    scheme,
    scope: "tenant",
  });
  return { splits: res.splits ?? [], note: res.note };
}

/** One `@expect` line of a competency question, as declared (RFC GQ P7.3). */
export interface OntologyDeclaredQuestionSource {
  form: "key" | "work" | "path";
  value: string;
  /** A work source's value split on its last `#`. */
  work_key?: string;
  anchor?: string;
}

/** One competency question of the Questions section, as declared (RFC GQ P7.3). */
export interface OntologyDeclaredQuestion {
  chunk_id?: string;
  question: string;
  /** The group headings above it, outermost first. */
  groups?: string[];
  sources?: OntologyDeclaredQuestionSource[];
  issues?: string[];
}

/** One `@expect` line of a competency question, as a run resolved it (RFC GQ P7.4). */
export interface OntologyQuestionSource {
  form: "key" | "work" | "path";
  value: string;
  /** The document it resolved to; absent, with `issue`, when it did not. */
  document_id?: string;
  /** Its place among the documents the search returned, 1 first; absent when it
   *  was not returned or the question was not run. */
  rank?: number;
  issue?: string;
  out_of_force?: boolean;
}

/** One competency question's run, in document order. */
export interface OntologyQuestionResult {
  chunk_id: string;
  question: string;
  groups?: string[];
  result: "pass" | "fail" | "unresolved" | "not_run";
  sources: OntologyQuestionSource[] | null;
  /** A resolved source's document rests on what the plan's changes retire or delete. */
  out_of_force: boolean;
  /** It passes now and every source that put it among the first documents is out of force. */
  would_fail: boolean;
}

/** A run of the tenant ontology's competency questions (RFC GQ P7.4). Nothing is
 *  stored; no document title is returned. */
export interface OntologyQuestionsRun {
  ran: number;
  pass: number;
  fail: number;
  unresolved: number;
  not_run: number;
  /** False when any question was not run. */
  complete: boolean;
  top_documents: number;
  backend: string;
  /** Why questions were not run when the reason is the server's. */
  unavailable?: string;
  issues: string[] | null;
  /** Set when a retire or delete was counted against the sources. */
  note?: string;
  questions: OntologyQuestionResult[] | null;
}

/** A question that passed before an ontology write and not after it. */
export interface OntologyQuestionChange {
  chunk_id: string;
  question: string;
  result: "fail" | "unresolved" | "not_run" | "absent";
}

/** The questions run before and after an accept or a rollback (RFC GQ P7.4b). */
export interface OntologyQuestionsCompare {
  before: OntologyQuestionsRun;
  after?: OntologyQuestionsRun;
  stopped_passing: OntologyQuestionChange[] | null;
  unavailable?: string;
  note?: string;
}

/** One factor of a declared measure (RFC GM P8.1). */
export interface OntologyMeasureFactor {
  name: string;
  /** The source as written. */
  source: string;
  kind: "placement" | "member" | "path" | "edge" | "constant";
  path?: string[];
  field?: string;
  qualifier?: string;
  value?: number;
}

/** One declared lens (RFC HU P4): a section of the embedding space a scheme can arrange documents in. */
export interface OntologyLens {
  name: string;
  meaning?: string;
  kind?: "subspace" | "raw" | "aspect";
  /** A subspace lens's anchor texts, in the order written. */
  anchors?: string[];
  /** An aspect lens's question (RFC HU P7): what a model answers per document. */
  question?: string;
  /** A scheme whose directions the lens removes (@excluding). */
  excluding?: string;
  in_force: boolean;
  chunk_id?: string;
  issues?: string[];
  entry_status?: "retired";
  locked?: boolean;
}

/** One declared measure (RFC GM P8.1): a series the tenant defines over a taxonomy. */
export interface OntologyMeasure {
  name: string;
  /** What it reads, in plain words. */
  meaning?: string;
  taxonomy?: string;
  members?: string;
  subject?: { relation: string; class: string };
  period?: { unit: "day" | "week" | "month"; field: string };
  factors?: OntologyMeasureFactor[];
  distinct_by?: { relation: string; combine: "max" | "mean" | "first" };
  rollup: boolean;
  /** Half-life in days. */
  decay_days?: number;
  /** clamp(sum / per, -1, 1) mapped linearly onto [lo, hi]. */
  scale?: { lo: number; hi: number; per: number };
  /** The only group that may read it. */
  acl?: string;
  /** False when the entry has any issue. */
  in_force: boolean;
  chunk_id?: string;
  issues?: string[];
  /** "retired" (RFC GQ): kept for reads, computed no more; absent when live. */
  entry_status?: "retired";
  /** The entry carries @locked (RFC GQ P2.3). */
  locked?: boolean;
}

/** One instance's adoption state (RFC FO P1c-2). */
export interface OntologyInstanceState {
  name: string;
  class?: string;
  /** The registry key — the same key the memory tier files facts about it under. */
  key?: string;
  /** retired: the instance is retired, its subject kept; skipped: its class is retired (RFC GQ P2.1). */
  state: "pending" | "adopted" | "linked" | "renamed" | "unchanged" | "error" | "retired" | "skipped";
  note?: string;
  /** The instance's entry carries @locked (RFC GQ P2.3). */
  locked?: boolean;
}

/** What instance adoption did, or (dry run) would do. */
export interface OntologyInstanceReport {
  instances?: OntologyInstanceState[];
  adopted: number;
  linked: number;
  renamed: number;
  statements: number;
  /** Subjects adopted from instances no longer declared — kept, never erased. */
  orphaned?: string[];
  errors?: string[];
}

/** One relation kind (RFC FO P1b). */
export interface OntologyRelation {
  name: string;
  /** The kind this one is a sub-kind of. */
  parent?: string;
  /** The name seen from the target end; a symmetric kind is its own. */
  inverse?: string;
  domain?: string[];
  range?: string[];
  symmetric?: boolean;
  asymmetric?: boolean;
  irreflexive?: boolean;
  transitive?: boolean;
  transitive_within?: string;
  functional?: boolean;
  qualifiers?: RelationQualifier[];
  discriminator?: string;
  dated?: boolean;
  walk?: boolean;
  auto_assert?: boolean;
  meaning?: string;
  renamed_from?: string;
  source: "base" | "tenant" | "reserved";
  issues?: string[];
  name_issue?: string;
  chunk_id?: string;
  /** "retired" (RFC GQ): kept for reads, offered for no new write; absent when live. */
  entry_status?: "retired";
  /** The entry carries @locked (RFC GQ P2.3): it cannot be renamed, moved, retired or deleted. */
  locked?: boolean;
}

export interface OntologyResponse {
  tenant: string;
  path: string;
  document_id?: string;
  root_chunk_id?: string;
  /** The root chunk's raw status — may be any string a document edit left there. */
  status: string;
  /** The decision derived from `status`. A typo'd status is not confirmed. */
  confirmed: boolean;
  /** False when the document doesn't exist and couldn't be created (no SQL Memory). */
  provisioned: boolean;
  /** This tenant's own types, reported whether or not they're in force. */
  terms: OntologyTerm[];
  /** What a run gets right now: the seed, plus the tenant layer if confirmed. */
  effective: OntologyTerm[];
  /**
   * Reader-level caveats the operator has to act on: the document had no per-entity
   * chunks and was read flat, or it nests deeper than the cap and was flattened. A
   * list because those are independent and more than one can hold at once.
   */
  notes?: string[];
  /** Entities in the document that are not in force: suggestions and rejections. */
  proposals?: OntologyProposal[];
  /** Standard type names this document does not declare — what `adopt` can copy in. */
  adoptable?: string[];
  // RFC FO — filled only for a SECTIONED document.
  /** Section kinds the document declares, in document order. */
  sections?: string[];
  /** The effective document-class tree (kept apart from `effective`). */
  document_classes?: OntologyTerm[];
  grammars?: OntologyGrammar[];
  /** The ontology root's revision — what facts written now are stamped with. */
  ontology_version?: number;
  /** RFC GQ P3.1: the first 16 hex of a hash of what the ontology declares now;
   *  "" when it could not be read whole. A release carries the one it had. */
  content_version?: string;
  /** Tenant-scope facts by the ontology version they were written under (0 = unknown). */
  fact_versions?: { version: number; count: number }[];
  /** chunks.type values in use in the tenant scope that no class declares. */
  undeclared_types?: { type: string; count: number }[];
  // RFC FO P1b — filled only when the document declares a Relations section.
  /** The tenant's own relation kinds as written. */
  relations?: OntologyRelation[];
  /** The vocabulary in force (reserved + standard + yours); empty while draft. */
  effective_relations?: OntologyRelation[];
  /** Standard kinds the document does not declare — what adopt can copy in. */
  adoptable_relations?: string[];
  statement_versions?: { version: number; count: number }[];
  /** Live statements of a dated kind that carry no date. */
  undated_statements?: number;
  // RFC FO P1c — filled only when the document declares a Schemes section.
  schemes?: OntologyScheme[];
  /** Concepts whose chunk lacks its mirror tag — confirming again fixes them. */
  scheme_mirror_stale?: string[];
  /** What the mirror changed, on the confirm that ran it. */
  scheme_mirror?: { concepts: number; stale?: string[]; added: number; removed: number };
  // RFC FO P1c-2 — filled only when the document declares an Instances section.
  /** Each instance's state as a confirm would leave it. */
  instances?: OntologyInstanceReport;
  /** What adoption did, on the confirm that ran it. */
  instance_adoption?: OntologyInstanceReport;
  // RFC GM P8.1 — filled only when the document declares a Measures section.
  /** The declared measures as written, each with in_force and its issues. */
  measures?: OntologyMeasure[];
  // RFC HU P4 — filled only when the document declares a Lenses section.
  /** The declared lenses as written, each with in_force and its issues. */
  lenses?: OntologyLens[];
  // RFC GQ P7.3 — filled only when the document declares a Questions section, and only
  // for the operator (a member's read leaves `questions` out of `sections` too).
  /** The competency questions as declared, in document order. */
  questions?: OntologyDeclaredQuestion[];
  /** The Questions section's own issues (a proposal under it, too deep, the cap). */
  question_issues?: string[];
  // RFC GQ P2.2 — the chunk of each tenant class and instance, by name as declared;
  // relations, schemes and concepts carry their own chunk_id.
  class_chunks?: Record<string, string>;
  instance_chunks?: Record<string, string>;
  /** RFC GQ P6.8: what the tenant's corpus uses and the ontology does not declare.
   *  On GET only; absent for a member. */
  signals?: OntologySignals;
  /** RFC GQ P7.4b: on an accept asked with run_questions only. */
  questions_run?: OntologyQuestionsCompare;
}

/** Whether this read of the ontology declares competency questions — only an
 *  operator's does. A write asks to run them (run_questions) only then. */
export function ontologyHasQuestions(r: OntologyResponse | null | undefined): boolean {
  return (r?.questions ?? []).length > 0;
}

/**
 * Plan retiring an ontology entry (RFC GQ P1): what rests on it and the fingerprint
 * the retire must carry. Writes nothing. POST /v1/_ontology/plan.
 */
export function planOntologyRetire(chunkId: string, runQuestions?: boolean): Promise<OntologyPlanResult> {
  return planOntologyChanges([{ op: "retire", entry: chunkId }], runQuestions);
}

/**
 * Retire an ontology entry (RFC GQ D3, D4): its status becomes `retired`, which the
 * runtime carries to its subtree. What rests on it is kept and readable; no new write
 * may use it. The operator's update_chunk, at the chunk's current revision, with the
 * fingerprint of a plan of the retire: an entry in use needs one (RFC GQ P2.4), and a
 * refusal (409 plan_required / plan_stale) is thrown with its code.
 */
export async function retireOntologyEntry(chunkId: string, planFingerprint: string): Promise<OntologyResponse> {
  const chunk = await documentGetChunk(chunkId, "tenant");
  await substratePost("/v1/_document", {
    op: "update_chunk",
    id: chunkId,
    revision: chunk.revision,
    scope: "tenant",
    status: "retired",
    plan_fingerprint: planFingerprint,
  });
  return getOntology();
}

/**
 * Delete an ontology entry. The runtime refuses it (entry_has_dependents, naming the
 * counts) while anything rests on the entry or its subtree, for every caller; the
 * refusal is thrown with the server's message.
 */
export async function deleteOntologyEntry(chunkId: string): Promise<OntologyResponse> {
  await substratePost("/v1/_document", { op: "delete_chunk", id: chunkId, scope: "tenant" });
  return getOntology();
}

/** Accept (put in force, in place) or reject (keep as a tombstone) a proposal. */
export function resolveOntologyProposal(
  chunkId: string,
  action: "accept" | "reject",
  tenant?: string,
  planFingerprint?: string,
  runQuestions?: boolean,
): Promise<OntologyResponse> {
  const q = tenant ? `?tenant=${encodeURIComponent(tenant)}` : "";
  // plan_fingerprint: accepting a change or retire proposal something rests on needs
  // a current plan's (RFC GQ P4.2); a refusal (409 plan_required / plan_stale) is
  // thrown with its code. run_questions (accept only, RFC GQ P7.4b) answers
  // questions_run: the questions run before and after the accept.
  const body: Record<string, unknown> = { chunk_id: chunkId, action };
  if (planFingerprint) body.plan_fingerprint = planFingerprint;
  if (runQuestions && action === "accept") body.run_questions = true;
  return postJSON<OntologyResponse>(`/v1/_ontology/proposals${q}`, JSON.stringify(body));
}

/**
 * Plan direct changes to ontology entries (RFC GQ P1): what rests on them and the
 * fingerprint a change must carry. Writes nothing. POST /v1/_ontology/plan.
 */
export function planOntologyChanges(changes: OntologyPlanChange[], runQuestions?: boolean): Promise<OntologyPlanResult> {
  // run_questions (RFC GQ P7.4) adds `questions`: each competency question's run now,
  // and which of them rest on what the changes retire or delete.
  const body = runQuestions ? { changes, run_questions: true } : { changes };
  return postJSON<OntologyPlanResult>("/v1/_ontology/plan", JSON.stringify(body));
}

/**
 * Plan moving a scheme's concepts (RFC GM P1.5 PR7): into a scheme document or back
 * inline, by where the concepts are now. Writes nothing; the move needs this plan's
 * fingerprint. No parent is sent, so a move into a document creates the document.
 */
export function planOntologySchemeMove(schemeChunkId: string, runQuestions?: boolean): Promise<OntologyPlanResult> {
  return planOntologyChanges([{ op: "move_scheme", entry: schemeChunkId }], runQuestions);
}

/** What an applied scheme move did (POST /v1/_ontology/schemes/move). */
export interface OntologySchemeMoveReport {
  scheme: { chunk_id: string; name: string; section: string; kind: string };
  to: "document" | "inline";
  /** The documents the concepts left and went to. */
  from_document: string;
  to_document: string;
  /** The move created to_document. */
  document_created?: boolean;
  /** The scheme's concepts in force, and every chunk moved (proposals and retired included). */
  concepts: number;
  chunks: number;
  content_version_before: string;
  content_version: string;
  /** The release taken of the ontology the move left (absent: none). */
  release?: number;
  notes?: string[];
  warnings?: string[];
}

export interface MoveOntologySchemeResult {
  tenant: string;
  move: OntologySchemeMoveReport;
}

/**
 * Move a scheme's concepts into a scheme document (to "document"; with no document_id
 * the server creates one) or back inline, with the fingerprint of a plan of {op:
 * move_scheme}. A refusal is thrown as an ApiError with its code: plan_required /
 * plan_stale (409), scheme_move_refused (409), entry_not_found (404), invalid_request
 * (422). A refusal's body may carry a partial `move`; it is never read as applied.
 * No ?tenant= is sent: the page plans without one too, and the fingerprint must come
 * from a plan of the same focus.
 */
export function moveOntologyScheme(
  scheme: string,
  to: "document" | "inline",
  fingerprint: string,
): Promise<MoveOntologySchemeResult> {
  return postJSON<MoveOntologySchemeResult>("/v1/_ontology/schemes/move", JSON.stringify({ scheme, to, fingerprint }));
}

/** What POST /v1/_ontology/schemes/document made (RFC GM P1.5): the empty scheme
 *  document now named by the scheme entry's @document, and the ontology's version. */
export interface CreateOntologySchemeDocumentResult {
  scheme: string;
  document_id: string;
  path: string;
  content_version: string;
}

/** A refused scheme-document request (400/404/409/422): `code` and `error`, plus the
 *  current `fingerprint` on plan_required / plan_stale. */
export interface CreateOntologySchemeDocumentRefusal {
  status: number;
  code?: string;
  error?: string;
  fingerprint?: string;
}

/**
 * Give an EMPTY scheme (no concepts, nothing under its entry, no @document) a new empty
 * scheme document and point the entry at it. title and path default on the server
 * ("<scheme> concepts", "<ontology path>-schemes/<slug>"); empty ones are not sent. A
 * refusal is returned with its body (a plan refusal's fingerprint lets the operator
 * send it again); a 403 or 503 throws. No ?tenant= is sent, as for the scheme move.
 */
export async function createOntologySchemeDocument(req: {
  scheme: string;
  title?: string;
  path?: string;
  fingerprint?: string;
}): Promise<{ ok: true; data: CreateOntologySchemeDocumentResult } | { ok: false; refusal: CreateOntologySchemeDocumentRefusal }> {
  const body: Record<string, string> = { scheme: req.scheme };
  if (req.title?.trim()) body.title = req.title.trim();
  if (req.path?.trim()) body.path = req.path.trim();
  if (req.fingerprint) body.fingerprint = req.fingerprint;
  const r = await jsonFetchAllowing<CreateOntologySchemeDocumentResult>("/v1/_ontology/schemes/document", [400, 404, 409, 422], {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
  if (r.ok) return r;
  const b = (r.body ?? {}) as { code?: unknown; error?: unknown; fingerprint?: unknown };
  return {
    ok: false,
    refusal: {
      status: r.status,
      code: typeof b.code === "string" ? b.code : undefined,
      error: typeof b.error === "string" ? b.error : undefined,
      fingerprint: typeof b.fingerprint === "string" ? b.fingerprint : undefined,
    },
  };
}

/** Run the competency questions now: a plan with no changes (RFC GQ P7.4). Writes nothing. */
export function runOntologyQuestions(): Promise<OntologyPlanResult> {
  return planOntologyChanges([], true);
}

/**
 * Copy a standard type into the document so it can be extended or subclassed. The
 * fields come from the seed server-side; the caller sends only the name.
 */
export function adoptOntologyType(
  name: string,
  tenant?: string,
  section?: "relations",
): Promise<OntologyResponse> {
  const q = tenant ? `?tenant=${encodeURIComponent(tenant)}` : "";
  const body = section ? { name, section } : { name };
  return postJSON<OntologyResponse>(`/v1/_ontology/adopt${q}`, JSON.stringify(body));
}

export function getOntology(tenant?: string): Promise<OntologyResponse> {
  const q = tenant ? `?tenant=${encodeURIComponent(tenant)}` : "";
  return jsonFetch<OntologyResponse>(`/v1/_ontology${q}`);
}

/**
 * GET /v1/_ontology?signals=all (RFC GQ P7.13): the ontology's state with the four
 * maintain signals in `signals`. It walks a plan per old entry, so the Health tab asks
 * it on demand, never on the page's load. A member's answer carries no signals.
 */
export function getOntologyMaintainSignals(tenant?: string): Promise<OntologyResponse> {
  const q = new URLSearchParams({ signals: "all" });
  if (tenant) q.set("tenant", tenant);
  return jsonFetch<OntologyResponse>(`/v1/_ontology?${q.toString()}`);
}

/** Flip the tenant layer on or off. The API accepts only these two values. */
export function setOntologyStatus(
  status: "confirmed" | "draft",
  tenant?: string,
): Promise<OntologyResponse> {
  const q = tenant ? `?tenant=${encodeURIComponent(tenant)}` : "";
  return postJSON<OntologyResponse>(
    `/v1/_ontology${q}`,
    JSON.stringify({ status }),
  );
}

// ---- Ontology releases (RFC GQ P3.4: GET /v1/_ontology/releases…) ----
//
// The same shapes as @loomcycle/client's OntologyRelease family (adapters/ts
// types.ts), declared here because the Web UI keeps its own api.ts. An
// operator's read: a member gets 403 on every one of these routes.

/** The header of one complete release: a copy of the ontology taken when it
 *  was confirmed, when an accepted change was applied or rolled back, or
 *  before either when the ontology had moved without one (catch_up). */
export interface OntologyRelease {
  seq: number;
  content_version: string;
  fingerprint: string;
  reason: "confirm" | "apply" | "rollback" | "catch_up" | string;
  /** The user who took it; absent when none was known. */
  actor?: string;
  /** Unix nanoseconds (beyond a JS number's exact range: display only). */
  created_at: number;
  /** How many chunks of the ontology document it copied. */
  entries: number;
  /** A subject erasure changed the release (an entry or its plan summary); its
   *  content_version stays as recorded, so its copy no longer hashes to it. */
  redacted?: boolean;
}

export interface ListOntologyReleasesResult {
  tenant: string;
  /** Newest first; at most the newest 50 are kept. */
  releases: OntologyRelease[] | null;
}

export interface GetOntologyReleaseResult {
  tenant: string;
  release: OntologyRelease;
  /** The plan summary of the change an `apply` release applied. */
  plan_summary?: Record<string, unknown>;
  /** The ontology the release copied, as Markdown. */
  export_md: string;
}

/** One side of a diff: a release (`seq`) or the ontology in force (`current`). */
export interface OntologyDiffSide {
  seq?: number;
  current?: boolean;
  content_version: string;
  /** The release on this side was changed by a subject erasure. */
  redacted?: boolean;
}

/** An entry as one side declares it. `directives` is its parsed declaration
 *  without name, status, meaning and parent. */
export interface OntologyEntryState {
  name: string;
  parent?: string;
  parent_name?: string;
  status?: string;
  meaning?: string;
  directives: Record<string, unknown> | null;
}

export type OntologyEntryChange = "renamed" | "moved" | "kind" | "status" | "meaning" | "directives";

/** One entry that differs, matched by chunk id (a rename is one changed entry). */
export interface OntologyEntryDiff {
  chunk_id: string;
  kind: string;
  change: "added" | "removed" | "changed" | "erased";
  changed?: OntologyEntryChange[];
  before?: OntologyEntryState;
  after?: OntologyEntryState;
}

export interface DiffOntologyReleasesResult {
  tenant: string;
  from: OntologyDiffSide;
  to: OntologyDiffSide;
  changes: OntologyEntryDiff[] | null;
  /** What a side could not read (e.g. entries under an uncopied proposal). */
  issues: string[] | null;
}

export function listOntologyReleases(): Promise<ListOntologyReleasesResult> {
  return jsonFetch<ListOntologyReleasesResult>("/v1/_ontology/releases");
}

export function getOntologyRelease(seq: number): Promise<GetOntologyReleaseResult> {
  return jsonFetch<GetOntologyReleaseResult>(`/v1/_ontology/releases/${encodeURIComponent(String(seq))}`);
}

/** Diff release `from` against release `to`, or against the ontology in force. */
export function diffOntologyReleases(from: number, to: number | "current"): Promise<DiffOntologyReleasesResult> {
  const q = new URLSearchParams({ from: String(from), to: String(to) });
  return jsonFetch<DiffOntologyReleasesResult>(`/v1/_ontology/releases/diff?${q}`);
}

// ---- The ontology job (RFC GQ P5.6: GET /v1/_ontology/job, POST …/resume) ----
//
// The same shape as @loomcycle/client's OntologyJobStatus. An operator's read
// and action: a member gets 403.

/** A job carrying a class rename or a concept re-tag through the stored rows
 *  of the tenant scope and every user and agent scope. */
export interface OntologyJobStatus {
  id: string;
  kind: "class_rename" | "concept_retag" | "placements" | string;
  entry: string;
  /** The old names (a class rename) or the old tags (a re-tag). */
  from: string[];
  /** The new name; for a re-tag the new tags joined by ", ". */
  to: string;
  to_tags?: string[];
  state: "pending" | "running" | "blocked" | "done" | "abandoned" | string;
  step?: string;
  /** Rows rewritten so far, by step. */
  done?: Record<string, number>;
  /** Why a blocked job cannot go on. */
  error?: string;
  /** Rows still under an old name in the scope the job is at. */
  remaining: number;
  scope?: "tenant" | "user" | "agent" | string;
  scopes_done?: number;
  scopes_total?: number;
  /** Unix nanoseconds (display only). */
  created_at?: number;
  updated_at?: number;
}

export interface OntologyJobResult {
  tenant: string;
  /** The unfinished job, else the one updated last; null when there never was one. */
  job: OntologyJobStatus | null;
}

/** The tenant's ontology job. Writes nothing. */
export function getOntologyJob(): Promise<OntologyJobResult> {
  return jsonFetch<OntologyJobResult>("/v1/_ontology/job");
}

/** Give the unfinished job one slice of work. `id` is required: the resume is
 *  refused unless that job is still the unfinished one. */
export function resumeOntologyJob(id: string): Promise<OntologyJobResult> {
  return postJSON<OntologyJobResult>("/v1/_ontology/job/resume", JSON.stringify({ id }));
}

// ---- Ontology rollback (RFC GQ P5.7: POST /v1/_ontology/rollback) ----
//
// The same shapes as @loomcycle/client's OntologyRollbackReport family. An
// operator's action: a member gets 403.

/** One write a rollback made: the op, the entry's chunk id and name. */
export interface OntologyRollbackStep {
  op: string;
  entry: string;
  name: string;
  /** The chunk an entry added back was written as (it gets a new id). */
  new_id?: string;
}

export interface OntologyRollbackReport {
  release: number;
  /** What the release declared, and what the ontology in force declares now. */
  release_content_version: string;
  content_version: string;
  /** Whether the two content versions are equal. */
  matches: boolean;
  risk: string;
  applied: OntologyRollbackStep[];
  /** The class-rename jobs the rollback's renames started. */
  rename_jobs?: OntologyJobStatus[];
  /** The release taken of the ontology the rollback left. */
  rollback_release?: number;
  notes?: string[];
  warnings?: string[];
}

export interface ApplyOntologyRollbackResult {
  tenant: string;
  rollback: OntologyRollbackReport;
  /** RFC GQ P7.4b: only when the rollback was asked with run_questions. */
  questions_run?: OntologyQuestionsCompare;
}

/** A rollback the server refused with a 409 or 422: the body carries `code` and
 *  `error`, plus `fingerprint` (plan_required / plan_stale) or `applied`
 *  (partially_applied). */
export interface OntologyRollbackFailure {
  status: number;
  body: { code?: string; error?: string; fingerprint?: string; applied?: OntologyRollbackStep[] } | null;
}

/** Plan rolling the ontology back to release `seq`. Writes nothing. */
export function planOntologyRollback(seq: number, runQuestions?: boolean): Promise<OntologyPlanResult> {
  return planOntologyChanges([{ op: "release", seq }], runQuestions);
}

/** Apply the plan of rolling back to release `seq` with that plan's fingerprint. A
 *  409 or 422 refusal is returned with its body whole (a partial rollback's list of
 *  writes can run past an error message's length); anything else throws. */
export async function applyOntologyRollback(
  seq: number,
  planFingerprint: string,
  runQuestions?: boolean,
): Promise<{ ok: true; data: ApplyOntologyRollbackResult } | { ok: false; failure: OntologyRollbackFailure }> {
  const body: Record<string, unknown> = { seq, plan_fingerprint: planFingerprint };
  if (runQuestions) body.run_questions = true;
  const r = await jsonFetchAllowing<ApplyOntologyRollbackResult>("/v1/_ontology/rollback", [409, 422], {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
  if (r.ok) return r;
  return { ok: false, failure: { status: r.status, body: r.body } };
}

// ---- Ontology subject merge (POST /v1/_ontology/subjects/merge) ----

/** One subject of the tenant ontology: its document, root chunk and key. */
export interface SubjectRef {
  document_id: string;
  root_chunk_id: string;
  natural_key: string;
}

/** What a merge did. statements_left stays on the duplicate for the links
 *  agent (an end the operator may not link, or a retired match on the
 *  survivor); not_announced says why memory/subjects heard nothing. */
export interface MergeSubjectsResult {
  tenant: string;
  duplicate: SubjectRef;
  survivor: SubjectRef;
  facts_moved: number;
  statements_repointed: number;
  statements_retired: number;
  statements_left: number;
  not_announced?: string;
}

/**
 * Fold one tenant subject into another, each named by document id or natural
 * key. The duplicate stays as a retired document naming the survivor.
 */
export function mergeSubjects(
  duplicate: string,
  survivor: string,
  tenant?: string,
): Promise<MergeSubjectsResult> {
  const q = tenant ? `?tenant=${encodeURIComponent(tenant)}` : "";
  return postJSON<MergeSubjectsResult>(
    `/v1/_ontology/subjects/merge${q}`,
    JSON.stringify({ duplicate, survivor }),
  );
}

// ---- Ontology subject binding (POST /v1/_ontology/subjects/principal) ----

/** What a bind or clear did. principal is the binding after the call ("" when
 *  cleared), previous the one before it; changed is false when the binding was
 *  already as asked. */
export interface BindSubjectPrincipalResult {
  tenant: string;
  document_id: string;
  root_chunk_id: string;
  natural_key: string;
  path?: string;
  principal: string;
  previous?: string;
  changed: boolean;
}

/**
 * Bind a tenant subject (document id or natural key) to the user it stands
 * for, or clear the binding with principal "". The server checks the caller,
 * that the document is a subject and that the user is registered in the tenant.
 */
export function bindSubjectPrincipal(
  subject: string,
  principal: string,
  tenant?: string,
): Promise<BindSubjectPrincipalResult> {
  const q = tenant ? `?tenant=${encodeURIComponent(tenant)}` : "";
  return postJSON<BindSubjectPrincipalResult>(
    `/v1/_ontology/subjects/principal${q}`,
    JSON.stringify({ subject, principal }),
  );
}

/** The user a subject root's fields bind it to; "" when none. */
export function subjectPrincipalOf(fields: unknown): string {
  if (!fields || typeof fields !== "object" || Array.isArray(fields)) return "";
  const p = (fields as Record<string, unknown>).principal;
  return typeof p === "string" ? p.trim() : "";
}

/** Reads the binding on a tenant document's root chunk: "" when it has none. */
export async function loadSubjectPrincipal(documentId: string, tenant?: string): Promise<string> {
  const browse = tenant ? { tenant } : undefined;
  const doc = await substratePost<{ root_chunk_id?: string }>(
    "/v1/_document",
    { op: "get_document", id: documentId, scope: "tenant" },
    browse,
  );
  if (!doc.root_chunk_id) return "";
  const root = await documentGetChunk(doc.root_chunk_id, "tenant", browse);
  return subjectPrincipalOf(root.fields);
}

// --- RFC AR: secure credential store (POST /v1/_credentialdef) ---

// CredentialScope buckets a stored secret. tenant = shared across the tenant;
// user = the calling principal's own subject (per-user tokens). The UI offers
// tenant | user; scope_id is derived server-side from the authoritative
// identity, never sent by the client.
export type CredentialScope = "tenant" | "user";

// CredentialMeta is one credential's METADATA — never the secret value (the API
// returns none for list/get). Mirrors the tool's credentialMeta output.
export interface CredentialMeta {
  name: string;
  scope: string;
  backend?: string;
  created_at?: string;
  updated_at?: string;
  expires_at?: string;
  status?: string;
  // The https URLs the value may be sent to. Absent = unrestricted;
  // [] = sent nowhere.
  allowed_urls?: string[];
  // The user name sent with the value (basic auth for a git source).
  username?: string;
  // Who placed it for its user or agent (RFC ID part B); absent for one its
  // owner wrote.
  placed_by?: string;
  // True when the member whose run stored it no longer holds the agent: it is
  // refused at use until stored again or deleted. Absent otherwise.
  former_holder?: boolean;
  // The same of who set lend_to: no child may use it through the lend until it
  // is set again. Absent otherwise.
  lend_former_holder?: boolean;
  // The child agents an agent-scope secret is lent to (RFC IK); absent when
  // none. Names and /-globs only, never a value.
  lend_to?: string[];
  // Only in the answer to a write that stored a value: whom it was lent to
  // before, when the write ended that lend.
  lend_to_dropped?: string[];
  // Present (true/false) only when expires_at is set: an expired credential is
  // kept for rotation but resolves nowhere.
  expired?: boolean;
  // RFC EP crypto keys: usage "crypto" plus the key's type and versions. Absent
  // on an ordinary credential. The key material itself is never returned.
  // usage "oauth" is an OAuth credential; its config and state are in `oauth`.
  usage?: "crypto" | "oauth";
  oauth?: OAuthCredentialInfo;
  key_type?: string;
  // True for a key type a quantum computer would break (elliptic-curve, RSA).
  quantum_vulnerable?: boolean;
  // The external KMS holding the key (vault, aws_kms, gcp_kms); absent for a
  // key held here. Its versions are the KMS's, rotated and retired there.
  key_backend?: string;
  current_version?: number;
  min_version?: number;
  versions?: CryptoKeyVersion[];
}

// CryptoKeyVersion is one version of a crypto key (metadata only). retired =
// below min_version: it no longer decrypts/verifies, and may be deleted.
export interface CryptoKeyVersion {
  version: number;
  created_at?: string;
  retired: boolean;
}

export interface CredentialListResponse {
  scope: string;
  credentials: CredentialMeta[];
}

// listCredentials returns metadata for the given scope (never a value).
export function listCredentials(
  scope: CredentialScope,
): Promise<CredentialListResponse> {
  return jsonFetch<CredentialListResponse>("/v1/_credentialdef", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ op: "list", scope }),
  });
}

// createCredential stores (or rotates) a secret. The plaintext `value` is
// write-only: the server encrypts it, masks it from the transcript, and never
// returns it. Returns the stored row's metadata.
export function createCredential(input: {
  scope: CredentialScope;
  name: string;
  value: string;
  // Omitted = no restriction (or keep the stored one on a rotation).
  allowed_urls?: string[];
  // Omitted = none (or keep the stored one on a rotation).
  username?: string;
}): Promise<CredentialMeta> {
  return jsonFetch<CredentialMeta>("/v1/_credentialdef", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ op: "create", ...input }),
  });
}

// listAgentPlacements lists the credentials an operator placed for an agent
// (RFC ID part B), each with its lend_to (RFC IK). Metadata only.
export function listAgentPlacements(agent: string): Promise<CredentialListResponse> {
  return jsonFetch<CredentialListResponse>("/v1/_credentialdef", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ op: "list", scope: "agent", scope_id: agent }),
  });
}

// setAgentCredentialLendTo changes which child agents a credential placed for
// an agent is lent to (RFC IK), without its value. Only its placer may.
export function setAgentCredentialLendTo(input: {
  agent: string;
  name: string;
  lend_to: string[];
}): Promise<CredentialMeta> {
  return jsonFetch<CredentialMeta>("/v1/_credentialdef", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ op: "set_lend_to", scope: "agent", scope_id: input.agent, name: input.name, lend_to: input.lend_to }),
  });
}

export function deleteCredential(input: {
  scope: CredentialScope;
  name: string;
}): Promise<{ name: string; scope: string; deleted: boolean }> {
  return jsonFetch("/v1/_credentialdef", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ op: "delete", ...input }),
  });
}

// --- RFC EP: crypto keys (credentials with usage "crypto") ---
// Same route and envelope as the calls above. A crypto key's material is never
// returned by any of them; each returns the key's metadata.

function credentialDefOp<T>(body: Record<string, unknown>): Promise<T> {
  return jsonFetch<T>("/v1/_credentialdef", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
}

// generateCryptoKey makes a new key server-side — nobody ever sees its material.
// The preferred way to create one. expires_at is RFC3339; omitted = no expiry.
export function generateCryptoKey(input: {
  scope: CredentialScope;
  name: string;
  key_type: string;
  expires_at?: string;
}): Promise<CredentialMeta> {
  return credentialDefOp<CredentialMeta>({ op: "generate", ...input });
}

// importCryptoKey stores existing key material as a crypto key (version 1). The
// `value` is write-only like createCredential's; key_encoding omitted lets the
// server pick the type's default.
export function importCryptoKey(input: {
  scope: CredentialScope;
  name: string;
  key_type: string;
  key_encoding?: string;
  value: string;
  expires_at?: string;
}): Promise<CredentialMeta> {
  return credentialDefOp<CredentialMeta>({ op: "create", usage: "crypto", ...input });
}

// rotateCryptoKey adds a new current version, generated server-side (no value
// is sent). Older versions stay usable until min_version is raised past them.
export function rotateCryptoKey(input: {
  scope: CredentialScope;
  name: string;
}): Promise<CredentialMeta> {
  return credentialDefOp<CredentialMeta>({ op: "rotate", ...input });
}

// setCryptoKeyMinVersion retires every version below min_version. It only goes
// up, and never past the current version.
export function setCryptoKeyMinVersion(input: {
  scope: CredentialScope;
  name: string;
  min_version: number;
}): Promise<CredentialMeta> {
  return credentialDefOp<CredentialMeta>({ op: "set_min_version", ...input });
}

// deleteCryptoKeyVersion destroys one RETIRED version's material (the server
// refuses an unretired one).
export function deleteCryptoKeyVersion(input: {
  scope: CredentialScope;
  name: string;
  version: number;
}): Promise<CredentialMeta> {
  return credentialDefOp<CredentialMeta>({ op: "delete_version", ...input });
}

// --- OAuth credentials (usage "oauth"): connect by approving a device code,
// or (RFC IM) by the authorization code flow in a new tab ---
// Same route and envelope. None of these returns a token, the device code or
// a client secret.

export type OAuthState = "pending_connect" | "connected" | "needs_reauth" | "revoked";

// OAuthCredentialInfo is an OAuth credential's config and state as list/get
// report them. connected_as is display-only (the account the grant is for).
export interface OAuthCredentialInfo {
  resource: string;
  registration?: string;
  state: OAuthState;
  issuer?: string;
  scopes?: string[];
  token_endpoint_auth?: string;
  // A static client's id (RFC IM). Its secret is never returned.
  client_id?: string;
  // The flow the config fixes; absent for the default (code for a static
  // client, device for a dynamic one).
  flow?: OAuthFlow;
  authorize_params?: OAuthAuthorizeParams;
  // A static client's redirect URI, for its owner to register with the
  // authorization server; absent without LOOMCYCLE_PUBLIC_URL.
  redirect_uri?: string;
  connected_as?: string;
  connected_at?: string;
  last_refresh_at?: string;
  access_expires_at?: string;
  // A code and one fixed sentence, never token material.
  last_error?: string;
}

export type OAuthFlow = "code" | "device";

// The keys an OAuth credential may add to the code flow's authorization URL.
export const OAUTH_AUTHORIZE_PARAM_KEYS = ["access_type", "prompt", "include_granted_scopes", "login_hint", "hd"] as const;
export type OAuthAuthorizeParamKey = (typeof OAUTH_AUTHORIZE_PARAM_KEYS)[number];
export type OAuthAuthorizeParams = Partial<Record<OAuthAuthorizeParamKey, string>>;

// OAuthConnectStart is what a connect start answers, by flow.
export type OAuthConnectStart = OAuthDeviceConnectStart | OAuthCodeConnectStart;

// OAuthDeviceConnectStart: open verification_uri (or the _complete form,
// which carries the code) and enter user_code. interval is the server's poll
// spacing in seconds. flow is absent from a server older than RFC IM.
export interface OAuthDeviceConnectStart {
  name: string;
  scope: string;
  status: OAuthState;
  flow?: "device";
  user_code: string;
  verification_uri: string;
  verification_uri_complete?: string;
  expires_in: number;
  interval: number;
}

// OAuthCodeConnectStart: open authorization_url in a tab of this browser,
// approve, and confirm on the page loomcycle then shows; the state lasts
// expires_in seconds.
export interface OAuthCodeConnectStart {
  name: string;
  scope: string;
  status: OAuthState;
  flow: "code";
  authorization_url: string;
  expires_in: number;
  redirect_uri?: string;
}

// OAuthCredentialInput is the oauth object of an OAuth credential's create.
// client.client_secret is write-only: sealed at create, never returned.
export interface OAuthCredentialInput {
  resource: string;
  issuer?: string;
  scopes?: string[];
  client?: {
    registration?: "dynamic" | "static";
    token_endpoint_auth?: "none" | "client_secret_basic" | "client_secret_post";
    client_id?: string;
    client_secret?: string;
    flow?: OAuthFlow;
  };
  authorize_params?: OAuthAuthorizeParams;
}

// createOAuthCredential creates an OAuth credential, pending_connect.
export function createOAuthCredential(input: {
  scope: CredentialScope;
  name: string;
  oauth: OAuthCredentialInput;
  allowed_urls?: string[];
}): Promise<CredentialMeta> {
  return credentialDefOp<CredentialMeta>({ op: "create", usage: "oauth", ...input });
}

export interface OAuthCredentialRef {
  scope: CredentialScope;
  name: string;
}

// oauthConnectStart starts a connect by the credential's own flow. A second
// start supersedes the first: only the newest code or state is ever approved.
export function oauthConnectStart(input: OAuthCredentialRef): Promise<OAuthConnectStart> {
  return credentialDefOp<OAuthConnectStart>({ op: "oauth_connect_start", ...input });
}

// oauthConnectStatus reads the credential's state (and, when the replica that
// started the connect is gone, advances it one poll step server-side).
export function oauthConnectStatus(input: OAuthCredentialRef): Promise<CredentialMeta> {
  return credentialDefOp<CredentialMeta>({ op: "oauth_connect_status", ...input });
}

// oauthDisconnect revokes the grant (best effort) and clears it; the
// credential stays, state revoked, ready to connect again.
export function oauthDisconnect(input: OAuthCredentialRef): Promise<CredentialMeta> {
  return credentialDefOp<CredentialMeta>({ op: "oauth_disconnect", ...input });
}

// --- RFC AV: token-usage & cost report (GET /v1/_usage) ---

// UsageAggregate is one grouped row. Only the dimensions in the query's
// group_by are populated; the rest are "".
export interface UsageAggregate {
  tenant_id?: string;
  user_id?: string;
  provider?: string;
  model?: string;
  credential_source?: string; // operator | tenant | user
  purpose?: string; // chat | gateway | consolidation | rerank | … | ocr | stt | tts | image_generation | …
  tier?: string;
  user_tier?: string;
  agent?: string;
  class?: string; // foreground | background
  // Start of the UTC period the row sums, when the request asked for a bucket.
  period?: string;
  // The row folds every value of the first dimension outside the request's top.
  other?: boolean;
  // Characters text-to-speech and embedding calls sent.
  input_chars?: number;
  input_tokens: number;
  output_tokens: number;
  cache_creation_tokens: number;
  cache_read_tokens: number;
  cost: number;
  currency?: string;
  call_count: number;
  unpriced_calls: number;
  // Seconds of audio the group's calls transcribed (stt), spoke (tts) or made
  // (sounds and music); absent when it has none.
  audio_seconds?: number;
  // Pictures, sounds and pieces of music made; absent when none.
  pieces?: number;
}

export interface UsageReportResponse {
  group_by: string[];
  from?: string;
  to?: string;
  bucket?: string;
  rows: UsageAggregate[];
  // The oldest instant the per-call ledger holds; hour buckets and the agent
  // dimension stop there. Absent when nothing is archived.
  detail_since?: string;
}

export interface UsageReportParams {
  group_by?: string; // comma list of report dimensions
  from?: string; // RFC3339
  to?: string; // RFC3339
  tenant?: string; // admin-only focus; ignored for a tenant operator
  bucket?: "hour" | "day" | "week" | "month";
  top?: number;
  top_by?: "cost" | "tokens" | "calls";
  // Filters by dimension name (any but tenant), values OR'd.
  filters?: Record<string, string[] | undefined>;
}

export function getUsage(
  params: UsageReportParams = {}
): Promise<UsageReportResponse> {
  const q = new URLSearchParams();
  if (params.group_by) q.set("group_by", params.group_by);
  if (params.from) q.set("from", params.from);
  if (params.to) q.set("to", params.to);
  if (params.tenant) q.set("tenant", params.tenant);
  if (params.bucket) q.set("bucket", params.bucket);
  if (params.top) q.set("top", String(params.top));
  if (params.top_by) q.set("top_by", params.top_by);
  for (const [dim, vals] of Object.entries(params.filters ?? {})) {
    if (vals && vals.length > 0) q.set(dim, vals.join(","));
  }
  const qs = q.toString();
  return jsonFetch<UsageReportResponse>(`/v1/_usage${qs ? "?" + qs : ""}`);
}

// UsageSpeed is how fast one model answered in a window (RFC FM D6): over its
// latest timed calls, the median and 95th-percentile duration, the median time
// to the first token and the median output tokens per second.
export interface UsageSpeed {
  provider: string;
  model: string;
  calls: number;
  duration_p50_ms: number;
  duration_p95_ms: number;
  ttft_p50_ms?: number;
  output_tokens_per_s?: number;
}

export interface UsageSpeedResponse {
  from?: string;
  to?: string;
  detail_since?: string;
  models: UsageSpeed[];
}

// getUsageSpeed reads GET /v1/_usage/speed with the report's window, tenant
// focus and filters.
export function getUsageSpeed(params: Omit<UsageReportParams, "group_by" | "bucket" | "top" | "top_by"> = {}): Promise<UsageSpeedResponse> {
  const q = new URLSearchParams();
  if (params.from) q.set("from", params.from);
  if (params.to) q.set("to", params.to);
  if (params.tenant) q.set("tenant", params.tenant);
  for (const [dim, vals] of Object.entries(params.filters ?? {})) {
    if (vals && vals.length > 0) q.set(dim, vals.join(","));
  }
  const qs = q.toString();
  return jsonFetch<UsageSpeedResponse>(`/v1/_usage/speed${qs ? "?" + qs : ""}`);
}

// UsageMedia is what one tenant's surface media store holds (RFC IR §4.7).
export interface UsageMedia {
  tenant_id: string;
  enabled: boolean;
  used_bytes: number;
  limit_bytes: number;
}

// getUsageMedia reads GET /v1/_usage/media: a tenant operator's own tenant,
// or the one an admin names. A member gets a 403.
export function getUsageMedia(tenant?: string): Promise<UsageMedia> {
  return jsonFetch<UsageMedia>(`/v1/_usage/media${tenant ? "?tenant=" + encodeURIComponent(tenant) : ""}`);
}

// --- RFC AW: per-scope token budgets (GET/PUT/DELETE /v1/_limits) ---

// TokenLimit is one token_limits row plus its live month-to-date usage
// (mirrors limitRowResponse). soft_limit/hard_limit are number|null — null
// (the wire omits an unset tier) means "no ceiling on that severity". `used`
// is the scope's calendar-month token total. Tenant-scoped server-side: a
// substrate:tenant operator sees only its own tenant + users; admin sees all
// (or one tenant via ?tenant=).
export interface TokenLimit {
  tenant_id?: string;
  scope: string; // operator | tenant | user
  scope_id?: string; // tenant id / user subject; "" for operator-global
  soft_limit: number | null;
  hard_limit: number | null;
  used: number;
  updated_at?: string;
  updated_by?: string;
}

export interface LimitsResponse {
  limits: TokenLimit[];
}

// listLimits fetches the budgets visible to the caller. tenant is the admin-
// only focus (?tenant=); ignored server-side for a tenant operator.
export function listLimits(tenant?: string): Promise<LimitsResponse> {
  const q = tenant ? `?tenant=${encodeURIComponent(tenant)}` : "";
  return jsonFetch<LimitsResponse>(`/v1/_limits${q}`);
}

// WalkGroup is how many team walks of one group run at once (RFC JR), and how
// many run and wait now.
export interface WalkGroup {
  tenant: string;
  name: string;
  max_running: number;
  running: number;
  queued: number;
  updated_at?: string;
  updated_by?: string;
}

export function listWalkGroups(tenant?: string): Promise<{ groups: WalkGroup[] }> {
  return jsonFetch<{ groups: WalkGroup[] }>(withTenant("/v1/_walk_groups", tenant));
}

export function putWalkGroup(body: { name: string; max_running: number; tenant?: string }): Promise<WalkGroup> {
  return jsonFetch<WalkGroup>("/v1/_walk_groups", {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
}

// deleteWalkGroup answers 204, which jsonFetch cannot parse (see deleteLimit).
export async function deleteWalkGroup(name: string, tenant?: string): Promise<void> {
  const resp = await fetch(baseURL + withTenant("/v1/_walk_groups", tenant, { name }), {
    method: "DELETE",
    credentials: "same-origin",
  });
  if (!resp.ok) throw new Error(`${resp.status} ${await resp.text()}`);
}

// LimitPutBody upserts one budget row. Send a number to set a tier, or null /
// omit to leave it unset. tenant_id addresses a tenant (admin only); a tenant
// operator's tenant is stamped from the principal server-side, and the
// operator scope + any cross-tenant write is refused (403) for a tenant
// operator. scope_id is the user subject (scope=user); it must be empty for
// scope=tenant and scope=operator.
export interface LimitPutBody {
  tenant_id?: string;
  scope: string;
  scope_id?: string;
  soft_limit?: number | null;
  hard_limit?: number | null;
}

export function putLimit(body: LimitPutBody): Promise<TokenLimit> {
  return jsonFetch<TokenLimit>("/v1/_limits", {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
}

// deleteLimit removes a budget row (→ unlimited again). 204 No Content, so it
// uses a raw fetch (jsonFetch would choke parsing the empty body) — mirrors
// deleteSnapshot. tenant is the admin-only focus (ignored for a tenant op).
export async function deleteLimit(
  scope: string,
  scopeId?: string,
  tenant?: string,
): Promise<void> {
  const q = new URLSearchParams();
  q.set("scope", scope);
  if (scopeId) q.set("scope_id", scopeId);
  if (tenant) q.set("tenant", tenant);
  const resp = await fetch(baseURL + `/v1/_limits?${q.toString()}`, {
    method: "DELETE",
    credentials: "same-origin",
  });
  if (!resp.ok) {
    if (redirectToLoginOn401(resp.status)) return;
    const body = await resp.text();
    throw apiError(resp.status, resp.statusText, body);
  }
}

// --- Tenant trace export (GET/PUT/DELETE /v1/_telemetry, POST /v1/_telemetry:test) ---
//
// Where a tenant's own spans go beside the operator's export. Admin (any tenant,
// via `tenant`) or tenant operator (its own); a member is refused. While the
// operator has the feature off, every route answers 404 `feature_disabled`.

// TelemetryPolicy is a tenant's stored export policy. headers_credential is the
// NAME of a tenant credential, never its value.
export interface TelemetryPolicy {
  endpoint: string;
  protocol: string; // http/protobuf | grpc
  headers_credential?: string;
  signals: string[];
  sampler_ratio: number;
  updated_at?: string;
  updated_by?: string;
  // content_capture "on" records the tenant's runs' content on its spans;
  // content_max_chars is the cut of each captured field.
  content_capture?: "off" | "on";
  content_max_chars?: number;
}

// TelemetryStatus is the export as the replica that answered sees it — each
// replica exports on its own, so the counters are that replica's alone.
export interface TelemetryStatus {
  replica?: string;
  exporting: boolean;
  exported_spans: number;
  dropped_spans: number;
  export_failures: number;
  last_success_at?: string;
  last_error?: string;
  last_error_at?: string;
}

export interface TelemetryTest {
  ok: boolean;
  error?: string;
  duration_ms: number;
}

export interface TelemetryResult {
  tenant: string;
  policy: TelemetryPolicy | null;
  status?: TelemetryStatus;
  deleted?: boolean;
  test?: TelemetryTest;
}

// TelemetryPolicyInput is the PUT body. Omitted fields take the server's
// defaults (protocol http/protobuf, signals traces, ratio 1 or the operator's cap).
export interface TelemetryPolicyInput {
  endpoint: string;
  protocol?: string;
  headers_credential?: string;
  signals?: string[];
  sampler_ratio?: number;
  content_capture?: "off" | "on";
  content_max_chars?: number;
}

// telemetryCall throws with the server's own sentence as the message: a refused
// policy's 400 says what to change ("endpoint must use https", "restrict its
// allowed_urls to the endpoint"), and a status line plus raw JSON would bury it.
async function telemetryCall(method: string, path: string, tenant?: string, body?: unknown): Promise<TelemetryResult> {
  const resp = await fetch(baseURL + withTenant(path, tenant), {
    method,
    credentials: "same-origin",
    headers:
      body === undefined
        ? { Accept: "application/json" }
        : { Accept: "application/json", "Content-Type": "application/json" },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (!resp.ok) {
    if (redirectToLoginOn401(resp.status)) return new Promise<TelemetryResult>(() => {});
    throw apiError(resp.status, resp.statusText, await resp.text(), { serverMessage: true });
  }
  return resp.json() as Promise<TelemetryResult>;
}

// tenant is the admin's focus; a tenant operator leaves it empty (naming another
// tenant is refused, not silently answered for its own).
export function getTelemetry(tenant?: string): Promise<TelemetryResult> {
  return telemetryCall("GET", "/v1/_telemetry", tenant);
}

export function putTelemetry(policy: TelemetryPolicyInput, tenant?: string): Promise<TelemetryResult> {
  return telemetryCall("PUT", "/v1/_telemetry", tenant, policy);
}

export function deleteTelemetry(tenant?: string): Promise<TelemetryResult> {
  return telemetryCall("DELETE", "/v1/_telemetry", tenant);
}

// testTelemetry sends one synthetic span to the stored destination; the outcome
// is `test` — a failed delivery is a 200 with test.ok false, not a thrown error.
export function testTelemetry(tenant?: string): Promise<TelemetryResult> {
  return telemetryCall("POST", "/v1/_telemetry:test", tenant);
}

// --- Model configuration changed while the service runs (/v1/_model_config, RFC IU) ---
//
// The types are @loomcycle/client's, kept the same by hand.

/** Which layer set an entry. */
export type ModelConfigSource = "yaml" | "deployment" | "tenant";

/** One model of a tier: an alias by name, or a provider and its model. */
export type ModelConfigCandidateInput = string | { provider: string; model: string };

/** Prices per million tokens unless the field says otherwise. */
export interface ModelConfigPriceInput {
  input?: number;
  output?: number;
  cache_write?: number;
  cache_write_long?: number;
  cache_read?: number;
  per_minute?: number;
  per_million_chars?: number;
  per_piece?: number;
  image_input?: number;
  image_output?: number;
  /** Three-letter code; the document's own when absent. */
  currency?: string;
}

/** A layer: what the deployment or a tenant changes, and nothing else. */
/** An endpoint a tenant brought (its policy's `own_providers` must allow it).
 *  Only a tenant's layer holds these. */
export interface ModelConfigOwnProvider {
  driver: "openai" | "anthropic" | "gemini" | "deepseek" | "ollama" | "vllm" | "llamacpp";
  /** An https address. */
  base_url: string;
  /** Names a credential in the tenant's own scope; absent = it takes no key. */
  credential?: string;
  max_context_tokens?: number;
  header_timeout_ms?: number;
  idle_timeout_ms?: number;
}

export interface ModelConfigLayer {
  providers?: Record<string, ModelConfigOwnProvider>;
  models?: Record<string, { provider: string; model?: string; model_pattern?: string; kind?: string }>;
  /** A tier's list is replaced whole and runs in the order written. */
  tiers?: Record<string, ModelConfigCandidateInput[]>;
  user_tiers?: Record<
    string,
    {
      tiers?: Record<string, ModelConfigCandidateInput[]>;
      provider_priority?: string[];
      fallback_on_error?: boolean;
      max_fallback_attempts?: number;
      retry_attempts?: number;
      rate_limit_cooldown_ms?: number;
    }
  >;
  provider_priority?: string[];
  defaults?: { provider?: string; model?: string };
  /** Keyed `provider/model`. */
  pricing?: { currency?: string; models?: Record<string, ModelConfigPriceInput> };
  /** Entries of a lower layer to take away. */
  hide?: { models?: string[]; tiers?: string[]; user_tiers?: string[] };
}

/** A JSON merge patch (RFC 7396) of a layer: `null` takes an entry out, so
 *  that the inherited one shows again. A list is replaced whole. */
export type ModelConfigPatch = MergePatch<ModelConfigLayer>;

/** T with every key optional and nullable, at any depth but inside a list. */
export type MergePatch<T> = T extends readonly unknown[]
  ? T
  : T extends object
    ? { [K in keyof T]?: MergePatch<T[K]> | null }
    : T;

/** One entry, by its path in the document, and what is wrong with it.
 *  `tenant` is set when a change of the deployment's breaks a tenant's. */
export interface ModelConfigIssue {
  path: string;
  message: string;
  tenant?: string;
}

export interface ModelConfigList {
  /** `model_only`: the entry names its provider beside the alias, so a change
   *  of the alias does not move it. */
  candidates: { alias?: string; provider?: string; model?: string; model_only?: boolean }[];
  /** They run in this order. Otherwise `provider_priority` orders them, and one
   *  on a provider it leaves out never runs. */
  list_order: boolean;
  source: ModelConfigSource;
  problem?: string;
}

/** A merged configuration; every entry names the layer that set it. */
export interface ModelConfigView {
  models: Record<
    string,
    { provider: string; model?: string; model_pattern?: string; kind?: string; source: ModelConfigSource; problem?: string }
  >;
  tiers: Record<string, ModelConfigList>;
  user_tiers: Record<
    string,
    {
      tiers: Record<string, ModelConfigList>;
      provider_priority?: string[];
      fallback_on_error: boolean;
      max_fallback_attempts?: number;
      retry_attempts?: number;
      rate_limit_cooldown_ms?: number;
      source: ModelConfigSource;
    }
  >;
  provider_priority: string[];
  provider_priority_source: ModelConfigSource;
  defaults: { provider?: string; model?: string; source: ModelConfigSource; problem?: string };
  pricing: { currency?: string; models: Record<string, ModelConfigPriceInput & { source: ModelConfigSource }> };
}

export interface ModelConfigProvider {
  id: string;
  driver: string;
  /** Whose key the tenant's runs would use; `none` when the provider needs
   *  none, `missing` when there is no key to use. */
  key: "none" | "tenant" | "operator" | "missing";
  /** The credential name that holds the tenant's own key. */
  key_name?: string;
  /** The tenant added it (`providers` of its layer). */
  own?: boolean;
  /** The last check of the provider; absent before the first. */
  reachable?: boolean;
  /** Why the tenant's policy keeps it from naming this provider. */
  refused?: string;
}

/** Where one agent runs under the default user tier. `fixed`: it names a
 *  concrete model or carries its own list, so changing tiers and aliases does
 *  not move it. */
export interface ModelConfigAgent {
  name: string;
  tier?: string;
  alias?: string;
  fixed?: boolean;
  provider?: string;
  model?: string;
  problem?: string;
}

/** Agents a change sends from one first choice to another. No `to`: their runs
 *  are refused after it, and `reason` says why. */
export interface ModelConfigMove {
  user_tier?: string;
  /** `provider/model`. */
  from?: string;
  to?: string;
  reason?: string;
  agents: string[];
}

/** What the operator lets a tenant change. */
export interface ModelConfigPolicy {
  self_service: boolean;
  providers: string[];
  models: string[];
  own_providers: boolean;
  operator_key: "allow" | "deny";
}

export interface ModelConfigRevision {
  revision: number;
  action: string;
  created_at?: string;
  created_by?: string;
  /** Only when the call named the revision. */
  layer?: ModelConfigLayer;
}

/** The outcome of one short, charged call to a model. */
export interface ModelConfigTest {
  ok: boolean;
  provider: string;
  model: string;
  /** Whose key paid. */
  key?: string;
  answer?: string;
  error?: string;
  duration_ms: number;
  input_tokens?: number;
  output_tokens?: number;
  cost?: number;
  currency?: string;
}

/** The answer of every model-configuration call: the layer it was about, and
 *  what the call returns. */
export interface ModelConfigResult {
  scope: "tenant" | "deployment";
  tenant?: string;
  /** The layer's current revision; 0 when it was never set. */
  revision: number;
  updated_at?: string;
  updated_by?: string;
  layer?: ModelConfigLayer;
  /** What runs resolve against. Absent while the stored configuration cannot be
   *  read (see `problems`). */
  effective?: ModelConfigView;
  /** The same without this layer. */
  inherited?: ModelConfigView;
  providers?: ModelConfigProvider[];
  agents?: ModelConfigAgent[];
  agents_truncated?: boolean;
  policy?: ModelConfigPolicy;
  /** The part of the policy an admin set for this tenant alone. */
  stored_policy?: Partial<ModelConfigPolicy>;
  /** This caller may change the layer. */
  can_edit: boolean;
  problems?: ModelConfigIssue[];
  /** Nothing was stored. */
  dry_run?: boolean;
  /** The change differs from what is stored. */
  changed?: boolean;
  warnings?: ModelConfigIssue[];
  moves?: ModelConfigMove[];
  revisions?: ModelConfigRevision[];
  test?: ModelConfigTest;
  models?: string[];
}

/** Whose layer a call is about; neither is the caller's own tenant. */
export interface ModelConfigTarget {
  scope?: "deployment";
  tenant?: string;
}

/** A refused call. `problems` names each entry the rules refuse. */
export class ModelConfigError extends ApiError {
  problems: ModelConfigIssue[] = [];
}

async function modelConfigCall(
  method: string,
  path: string,
  target: ModelConfigTarget,
  opts: { query?: Record<string, string>; body?: unknown } = {},
): Promise<ModelConfigResult> {
  const q = new URLSearchParams(opts.query);
  if (target.scope) q.set("scope", target.scope);
  if (target.tenant) q.set("tenant", target.tenant);
  const resp = await fetch(`${baseURL}/v1/_model_config${path}${q.size ? `?${q}` : ""}`, {
    method,
    credentials: "same-origin",
    headers: { Accept: "application/json", ...(opts.body === undefined ? {} : { "Content-Type": "application/json" }) },
    body: opts.body === undefined ? undefined : JSON.stringify(opts.body),
  });
  if (resp.ok) return resp.json() as Promise<ModelConfigResult>;
  if (redirectToLoginOn401(resp.status)) return new Promise<ModelConfigResult>(() => {});
  const raw = await resp.text();
  const e = apiError(resp.status, resp.statusText, raw, { serverMessage: true });
  const err = new ModelConfigError(e.message, e.status, e.code, e.acl, e.requiredScope, e.detail);
  try {
    const body = JSON.parse(raw) as { problems?: ModelConfigIssue[] };
    if (Array.isArray(body.problems)) err.problems = body.problems;
  } catch {
    // not JSON: a proxy's page, which the message already carries
  }
  throw err;
}

export const getModelConfig = (target: ModelConfigTarget) => modelConfigCall("GET", "", target);

/** The caller's own layer: its tenant's, or the deployment's for an admin of no
 *  tenant, who has no other and is refused without naming one. */
export const getOwnModelConfig = () =>
  getModelConfig({}).catch((e: unknown) => {
    if (e instanceof ApiError && e.status === 400) return getModelConfig({ scope: "deployment" });
    throw e;
  });

/** Stores the patch over base, or with `dryRun` only says what it would do. */
export const updateModelConfig = (target: ModelConfigTarget, patch: ModelConfigPatch, base: number, dryRun = false) =>
  modelConfigCall("PATCH", "", target, { body: { base_revision: base, patch, dry_run: dryRun } });

/** The history, or with `revision` that one in full. */
export const listModelConfigRevisions = (target: ModelConfigTarget, revision?: number) =>
  modelConfigCall("GET", "/revisions", target, revision ? { query: { revision: String(revision) } } : {});

export const restoreModelConfig = (target: ModelConfigTarget, revision: number, base: number, dryRun = false) =>
  modelConfigCall("POST", ":restore", target, { body: { revision, base_revision: base, dry_run: dryRun } });

/** One short, charged call. Without a provider, model is an alias. */
export const testModelConfigModel = (target: ModelConfigTarget, provider: string, model: string) =>
  modelConfigCall("POST", ":test", target, { body: { model, ...(provider ? { provider } : {}) } });

export const listModelConfigProviderModels = (target: ModelConfigTarget, provider: string) =>
  modelConfigCall("GET", `/providers/${encodeURIComponent(provider)}/models`, target);

/** What a tenant may change; null takes the tenant's own policy away. */
export const deleteModelConfig = (target: ModelConfigTarget, base: number) =>
  modelConfigCall("DELETE", "", target, { query: { base_revision: String(base) } });

export const setModelConfigPolicy = (target: ModelConfigTarget, policy: Partial<ModelConfigPolicy> | null) =>
  modelConfigCall("PUT", "/policy", target, { body: { policy } });

// ─── RFC EY / EZ — access control: groups, rule lists, bindings, decisions ───
//
// Every call is confined to the caller's tenant server-side; `tenant` is the
// admin's ?tenant= focus (ignored for a tenant operator). Members are refused
// the management routes (403) and may only ask the decision routes about
// themselves.

// AclSource marks an entry the config declares (`acls:` / `groups:` /
// `acl_bindings:`): listed beside the stored rows, never writable here. A
// stored row has no source.
export type AclSource = "config";

export interface GroupRow {
  tenant_id?: string;
  name: string;
  description?: string;
  // Set on a group an identity provider pushes; the server refuses member
  // writes to it (409 group_external).
  external_id?: string;
  // Absent on a config group, which has no stored row.
  created_at?: string;
  updated_at?: string;
  created_by?: string;
  source?: AclSource;
  // A config group's direct members (subjects) and member groups; a stored
  // group's members come from GET /v1/_groups/{name}.
  members?: string[];
  groups?: string[];
  // The password gates that list the group in manager_groups (RFC HT D4).
  // While listed, a binding on it, nesting it either way or an external_id
  // is refused (409 group_is_manager_group).
  manager_of_gates?: string[];
}

export interface GroupMember {
  tenant_id?: string;
  group: string;
  member_kind: "user" | "group";
  member_id: string;
  added_at: string;
  added_by?: string;
}

export interface GroupDetail {
  group: GroupRow;
  members: GroupMember[] | null;
  // Every group this one is (transitively) inside of, itself included.
  contained_in: string[] | null;
}

// AclDefRow is one rule list: a stored one, or (source "config") one the
// config declares, which has only a name, a description and its rules.
// `rules` is the wire rule array.
export interface AclDefRow {
  tenant_id?: string;
  name: string;
  version?: number;
  content_sha256?: string;
  catalog_version?: number;
  rules: Rule[];
  description?: string;
  created_at?: string;
  updated_at?: string;
  created_by?: string;
  // Absent while the list is live.
  retired_at?: string;
  source?: AclSource;
}

// AclList is a built-in baseline list (code constant, read-only).
export interface AclList {
  name: string;
  description?: string;
  rules: Rule[];
}

// AclBinding is one binding. A config binding (source "config") has no
// binding_id and no created_at; key it with bindingKey (BindingsTab).
export interface AclBinding {
  binding_id?: string;
  tenant_id?: string;
  acl: string;
  subject_kind: "user" | "group" | "token" | "tenant";
  subject_id?: string;
  // Absent when the binding has no expiry / is not retired.
  expires_at?: string;
  created_at?: string;
  created_by?: string;
  retired_at?: string;
  source?: AclSource;
  // The groups the binding does not apply to (RFC HT D1); absent when none.
  except_groups?: string[];
}

export interface AuthzReason {
  acl: string;
  version?: number;
  rule: number;
  effect: string;
}

export interface AuthzDecision {
  decision: boolean;
  outcome: string; // allow | deny | no_match
  reasons?: AuthzReason[];
  tenant_floor?: boolean;
  mode: string;
}

export interface AuthzTrace {
  acl: string;
  version?: number;
  rule: number;
  effect: string;
  matched: boolean;
  why: string;
}

export interface AuthzExplain {
  decision: AuthzDecision;
  traces: AuthzTrace[] | null;
  missing_acls?: string[] | null;
  applied_bindings: { id?: string; acl: string; subject_kind: string; subject_id?: string; expires_at?: string }[] | null;
  groups?: string[] | null;
}

export interface AuthzSimulateResult {
  request: unknown;
  now: AuthzDecision;
  with_draft: AuthzDecision;
  changed: boolean;
}

function withTenant(path: string, tenant?: string, extra?: Record<string, string>): string {
  const q = new URLSearchParams(extra);
  if (tenant) q.set("tenant", tenant);
  const qs = q.toString();
  return qs ? `${path}?${qs}` : path;
}

function postJSONBody<T>(path: string, body: unknown, tenant?: string): Promise<T> {
  return jsonFetch<T>(withTenant(path, tenant), {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
}

export function listGroups(tenant?: string): Promise<{ groups: GroupRow[] | null }> {
  return jsonFetch(withTenant("/v1/_groups", tenant));
}

export function getGroup(name: string, tenant?: string): Promise<GroupDetail> {
  return jsonFetch(withTenant(`/v1/_groups/${encodeURIComponent(name)}`, tenant));
}

export function upsertGroup(body: { name: string; description?: string }, tenant?: string): Promise<GroupRow> {
  return postJSONBody("/v1/_groups", body, tenant);
}

export function deleteGroup(name: string, tenant?: string): Promise<{ deleted: string }> {
  return jsonFetch(withTenant(`/v1/_groups/${encodeURIComponent(name)}`, tenant), { method: "DELETE" });
}

export function addGroupMember(group: string, kind: "user" | "group", id: string, tenant?: string): Promise<unknown> {
  return postJSONBody(`/v1/_groups/${encodeURIComponent(group)}/members`, { kind, id }, tenant);
}

export function removeGroupMember(group: string, kind: string, id: string, tenant?: string): Promise<unknown> {
  return jsonFetch(
    withTenant(`/v1/_groups/${encodeURIComponent(group)}/members/${encodeURIComponent(kind)}/${encodeURIComponent(id)}`, tenant),
    { method: "DELETE" },
  );
}

function aclDefOp<T>(body: Record<string, unknown>, tenant?: string): Promise<T> {
  return postJSONBody<T>("/v1/_acldef", body, tenant);
}

export function listAclDefs(includeRetired: boolean, tenant?: string): Promise<{ acls: AclDefRow[] | null; builtin: AclList[] | null }> {
  return aclDefOp({ op: "list", include_retired: includeRetired }, tenant);
}

export function getAclDef(name: string, tenant?: string): Promise<AclDefRow> {
  return aclDefOp({ op: "get", name }, tenant);
}

export function putAclDef(
  body: { name: string; description?: string; rules: Rule[] },
  tenant?: string,
): Promise<AclDefRow> {
  return aclDefOp({ op: "create", ...body }, tenant);
}

export function retireAclDef(name: string, tenant?: string): Promise<{ retired: string }> {
  return aclDefOp({ op: "retire", name }, tenant);
}

export function validateAclRules(
  rules: Rule[],
  tenant?: string,
): Promise<{ valid: boolean; rules: number; catalog_version: number }> {
  return aclDefOp({ op: "validate", rules }, tenant);
}

export function getAclCatalog(tenant?: string): Promise<AclCatalog> {
  return aclDefOp({ op: "catalog" }, tenant);
}

export function listAclBindings(includeRetired: boolean, tenant?: string): Promise<{ bindings: AclBinding[] | null }> {
  return jsonFetch(withTenant("/v1/_aclbinding", tenant, includeRetired ? { include_retired: "1" } : undefined));
}

// createAclBinding omits an empty expires_at and except_groups (the server
// reads "" as no expiry too; leaving them out keeps the request minimal).
export function createAclBinding(
  body: { acl: string; subject_kind: string; subject_id?: string; expires_at?: string; except_groups?: string[] },
  tenant?: string,
): Promise<AclBinding> {
  const out: Record<string, string | string[]> = { acl: body.acl, subject_kind: body.subject_kind };
  if (body.subject_id) out.subject_id = body.subject_id;
  if (body.expires_at) out.expires_at = body.expires_at;
  if (body.except_groups?.length) out.except_groups = body.except_groups;
  return postJSONBody("/v1/_aclbinding", out, tenant);
}

export function retireAclBinding(id: string, tenant?: string): Promise<{ retired: string }> {
  return jsonFetch(withTenant(`/v1/_aclbinding/${encodeURIComponent(id)}`, tenant), { method: "DELETE" });
}

export function authzEvaluate(req: EvaluationRequest, tenant?: string): Promise<AuthzDecision> {
  return postJSONBody("/v1/_authz/evaluation", req, tenant);
}

export function authzExplain(req: EvaluationRequest, tenant?: string): Promise<AuthzExplain> {
  return postJSONBody("/v1/_authz/explain", req, tenant);
}

export function authzSimulate(
  body: {
    subject?: { type: string; id: string };
    acls?: AclList[];
    bindings?: { acl: string; subject_kind: string; subject_id?: string; expires_at?: string }[];
    requests: EvaluationRequest[];
  },
  tenant?: string,
): Promise<{ results: AuthzSimulateResult[] | null; missing_acls?: string[] | null }> {
  return postJSONBody("/v1/_authz/simulate", body, tenant);
}

// ---- Statement review (GET /v1/_statements/review, POST /v1/_statements/rule
// and /revert) ----
//
// The same shapes as @loomcycle/client's ReviewQueueFilter / RuleStatementsResult;
// the Web UI keeps its own copy because it pins an older client.

/** Narrows the review queue and selects what a bulk ruling rules. Every field is
 *  optional and they combine with AND. The time bounds are text (RFC 3339, or unix
 *  nanoseconds as a decimal string): a nanosecond created_at does not fit a JS
 *  number exactly. */
export interface ReviewFilter {
  status?: string;
  kind?: string;
  kinds?: string[];
  /** A prefix of the method, e.g. `rule:` or `rule:citation`. */
  method?: string;
  actor?: string;
  document_id?: string;
  under_path?: string;
  from_document_id?: string;
  to_document_id?: string;
  from_under_path?: string;
  to_under_path?: string;
  min_confidence?: number;
  created_before?: string;
  created_after?: string;
  has_judge_verdict?: boolean;
  judge_verdict?: string;
  /** The judge's acceptances by their audit state; pair with status
   *  (asserted for pending and confirmed, rejected for overturned). */
  judge_audit?: string;
  /** The method / the kind exactly as stored (no prefix, no sub-kinds). */
  method_exact?: string;
  kind_exact?: string;
  /** The from-document's path prefix exactly as the summary computes it. */
  from_path_prefix?: string;
  /** The from-document is filed under no Path name (the summary's "" prefix). */
  from_unfiled?: boolean;
}

/** One row of the queue's summary: kind × method × from-path prefix × verdict. */
export interface ReviewGroupCount {
  kind: string;
  method: string;
  /** The from-document's Path name, first two segments; "" when filed nowhere. */
  from_path_prefix: string;
  /** attributes.judge.verdict; "" when none. */
  judge_verdict: string;
  count: number;
  /** The filter that selects exactly this group. Its created_before /
   *  created_after come back as JSON numbers of nanoseconds, which a JS number
   *  cannot hold exactly: groupsFromSummary puts the page's own text back. */
  filter?: ReviewFilter;
}

/** A queue row as list_statements renders it: the statement envelope, both
 *  ends' titles and documents, and up to three evidence rows. */
export interface ReviewStatement {
  id: string;
  from_id: string;
  to_id: string;
  kind: string;
  status?: string;
  method?: string;
  actor?: string;
  confidence?: number;
  created_at?: number;
  from_title?: string;
  to_title?: string;
  from_document_id?: string;
  to_document_id?: string;
  attributes?: Record<string, unknown>;
  /** part is "title" on a quote of the chunk's title; absent on a body quote. */
  evidence?: { id: string; quote: string; chunk_id?: string; part?: "body" | "title"; stale?: boolean }[];
  evidence_count?: number;
}

export interface ReviewQueueResponse {
  tenant: string;
  scope: string;
  statements: ReviewStatement[] | null;
  truncated?: boolean;
  next_cursor?: string;
  summary?: ReviewGroupCount[] | null;
  total?: number;
}

export interface RulingItem {
  id: string;
  status?: string;
  error?: string;
  message?: string;
}

export interface RuleStatementsResponse {
  tenant: string;
  scope: string;
  action: "accept" | "reject";
  dry_run: boolean;
  ruling_id?: string;
  /** What the selection matches that the caller may read; a real call's
   *  expect_count must repeat it. */
  matched: number;
  /** The part this call considers: at most `max` (1000), first in queue order. */
  selected: number;
  /** Of `selected`, the ones the caller may not rule on — counted, never named. */
  skipped: number;
  to_rule: number;
  ruled: number;
  failed: number;
  sample?: ReviewStatement[] | null;
  breakdown: { kind: string; method: string; count: number }[] | null;
  items?: RulingItem[] | null;
}

export interface RevertRulingResponse {
  tenant: string;
  scope: string;
  ruling_id: string;
  action: string;
  reverted: number;
  /** Left as they were: something changed them since the ruling. */
  changed: number;
  skipped: number;
  items: RulingItem[] | null;
}

export type ReviewScope = "tenant" | "user";

export interface RuleStatementsRequest {
  action: "accept" | "reject";
  ids?: string[];
  filter?: ReviewFilter;
  reason?: string;
  dry_run: boolean;
  expect_count?: number;
  max?: number;
  scope?: ReviewScope;
  /** Whose user documents (scope user): another subject's, for an operator. */
  scope_id?: string;
}

/** Where a review acts: the tenant scope, or a user scope — the caller's own,
 *  or with scopeId another subject's (an admin or tenant operator only). */
export interface ReviewWhere {
  scope?: ReviewScope;
  scopeId?: string;
  tenant?: string;
}

// reviewWhereQuery adds where a review acts to a query: scope_id only with
// the user scope (the tenant scope takes none).
function reviewWhereQuery(q: URLSearchParams, w: ReviewWhere): void {
  if (w.scope && w.scope !== "tenant") q.set("scope", w.scope);
  if (w.scope === "user" && w.scopeId) q.set("scope_id", w.scopeId);
  if (w.tenant) q.set("tenant", w.tenant);
}

// reviewQueueQuery is the queue's query string: each filter field as a
// parameter (kinds comma-joined), then the paging and summary options.
export function reviewQueueQuery(
  filter: ReviewFilter,
  opts: { summarize?: boolean; limit?: number; after?: string } & ReviewWhere = {},
): string {
  const q = new URLSearchParams();
  for (const [k, v] of Object.entries(filter)) {
    if (v === undefined || v === "" || (Array.isArray(v) && v.length === 0)) continue;
    q.set(k, Array.isArray(v) ? v.join(",") : String(v));
  }
  if (opts.summarize) q.set("summarize", "true");
  if (opts.limit !== undefined) q.set("limit", String(opts.limit));
  if (opts.after) q.set("after", opts.after);
  reviewWhereQuery(q, opts);
  const s = q.toString();
  return s ? `?${s}` : "";
}

/** The review queue, or with `summarize` its counts. A caller who may not review
 *  gets a 403 (`forbidden`). */
export function listReviewQueue(
  filter: ReviewFilter,
  opts: { summarize?: boolean; limit?: number; after?: string } & ReviewWhere = {},
): Promise<ReviewQueueResponse> {
  return jsonFetch<ReviewQueueResponse>(`/v1/_statements/review${reviewQueueQuery(filter, opts)}`);
}

/** A bulk ruling, or its dry run (`dry_run: true`). A real call must carry the
 *  dry run's `matched` as `expect_count`; a queue that changed in between is
 *  refused with 409 `queue_changed` and nothing is ruled. */
export function ruleStatements(req: RuleStatementsRequest, tenant?: string): Promise<RuleStatementsResponse> {
  return postJSONBody<RuleStatementsResponse>("/v1/_statements/rule", req, tenant);
}

/** Undoes a bulk ruling: each statement it ruled and nothing changed since goes
 *  back to its earlier status. */
export function revertRuling(rulingId: string, where: ReviewWhere = {}): Promise<RevertRulingResponse> {
  return postJSONBody<RevertRulingResponse>(
    "/v1/_statements/revert",
    {
      ruling_id: rulingId,
      ...(where.scope && where.scope !== "tenant" ? { scope: where.scope } : {}),
      ...(where.scope === "user" && where.scopeId ? { scope_id: where.scopeId } : {}),
    },
    where.tenant,
  );
}

/** One bulk ruling (accept / reject) or one revert of one (action revert:
 *  `ruled` is what it reverted, `failed` what had changed since). */
export interface RulingRecord {
  id: string;
  action: string;
  ruled_by: string;
  /** The subject that made the call. */
  actor?: string;
  reason?: string;
  /** The filter, or how many ids (never the ids); `reverts` on a revert. */
  selector: { filter?: ReviewFilter; ids_count?: number; max?: number; reverts?: string };
  matched: number;
  ruled: number;
  failed: number;
  skipped: number;
  /** Unix nanoseconds (beyond a JS number's exact range: display only). */
  created_at: number;
  reverted: boolean;
  reverted_at?: number;
  /** The latest revert's id, itself a record of the listing. */
  reverted_by?: string;
}

export interface ListRulingsResponse {
  tenant: string;
  scope: string;
  rulings: RulingRecord[] | null;
  next_cursor?: string;
}

/** The scope's bulk rulings and their reverts, newest first. An operator sees
 *  every ruling of the scope; a member only its own. */
/** One kind's line of the judge's agreement report: its acceptances, the
 *  sample marked for audit, and what people made of it. agreement is
 *  confirmed / (confirmed + overturned), absent until one is settled. */
export interface JudgeAgreementCounts {
  kind: string;
  accepted: number;
  sampled: number;
  pending: number;
  confirmed: number;
  overturned: number;
  agreement?: number;
}

export interface JudgeAgreementResponse {
  tenant: string;
  scope: ReviewScope;
  kinds: JudgeAgreementCounts[];
  total: JudgeAgreementCounts;
}

/** GET /v1/_statements/agreement — the judge's agreement report (an operator's). */
export function getJudgeAgreement(opts: ReviewWhere = {}): Promise<JudgeAgreementResponse> {
  const q = new URLSearchParams();
  reviewWhereQuery(q, opts);
  const s = q.toString();
  return jsonFetch<JudgeAgreementResponse>(`/v1/_statements/agreement${s ? `?${s}` : ""}`);
}

export function listRulings(opts: { limit?: number; after?: string } & ReviewWhere = {}): Promise<ListRulingsResponse> {
  const q = new URLSearchParams();
  if (opts.limit !== undefined) q.set("limit", String(opts.limit));
  if (opts.after) q.set("after", opts.after);
  reviewWhereQuery(q, opts);
  const s = q.toString();
  return jsonFetch<ListRulingsResponse>(`/v1/_statements/rulings${s ? `?${s}` : ""}`);
}

// ---- Document sync (RFC IC P4): the Sync panel on a document and a folder ----

/** A sync's direction; a binding keeps one, a sync may pass another. */
export type SyncDirection = "pull" | "push" | "both";

/** What a sync op names: one bound document, or one bound folder. */
export type SyncTarget = { document_id: string } | { under_path: string };

/** A binding as get_binding / list_bindings answer it. `bound` is false (and
 *  nothing else set) for a document or folder that is not bound. */
export interface SyncBinding {
  bound?: boolean;
  document_id?: string;
  under_path?: string;
  folder?: boolean;
  source?: string;
  remote_ref?: string;
  kind?: string;
  direction?: SyncDirection;
  conflict_rule?: "local" | "remote" | "hold";
  auto?: boolean;
  subject?: string;
  state?: string;
  last_sync_at?: number;
  last_outcome?: string;
  remote_revision?: string;
}

/** One conflict record (Document op=list_conflicts). */
export interface SyncConflict {
  id: string;
  document_id: string;
  anchor: string;
  part?: string;
  rule: string;
  kept: string;
  state: string;
  base: { body: string };
  local: { title: string; body: string };
  remote: { title: string; body: string };
  updated_at: number;
}

export function syncGetBinding(target: SyncTarget, scope: DocScope, browse?: BrowseScope): Promise<SyncBinding> {
  return substratePost("/v1/_document", { op: "get_binding", scope, ...target }, browse);
}

export function syncListFolders(scope: DocScope, browse?: BrowseScope): Promise<{ folders: SyncBinding[]; truncated: boolean }> {
  return substratePost("/v1/_document", { op: "list_bindings", scope }, browse);
}

/** sync (dryRun false) or diff_remote (dryRun true) with the given direction;
 *  the answer is the op's report, shown as it is. */
export function syncRun(
  target: SyncTarget,
  scope: DocScope,
  direction: SyncDirection,
  dryRun: boolean,
  browse?: BrowseScope,
): Promise<Record<string, unknown>> {
  return substratePost("/v1/_document", { op: dryRun ? "diff_remote" : "sync", scope, direction, ...target }, browse);
}

export function syncListConflicts(documentId: string, scope: DocScope, browse?: BrowseScope): Promise<{ conflicts: SyncConflict[]; truncated: boolean }> {
  return substratePost("/v1/_document", { op: "list_conflicts", scope, document_id: documentId }, browse);
}

export function syncResolveConflict(
  documentId: string,
  conflictId: string,
  take: "local" | "remote",
  scope: DocScope,
  browse?: BrowseScope,
): Promise<Record<string, unknown>> {
  return substratePost("/v1/_document", { op: "resolve_conflict", scope, document_id: documentId, conflict_id: conflictId, take }, browse);
}

// ───────────────────────────────────────────────────────────────────────────
// RFC HU P6 — the taxonomy studio. op=cluster and op=cluster_edit are an
// operator's (or a granted code agent's), so the page runs them off-run through
// POST /v1/_document as the signed-in operator, always at the tenant scope.

/** Where op=cluster writes its drafts. */
export const TAXONOMY_DRAFTS_PATH = "/taxonomies/.drafts";

/** The drafts under /taxonomies/.drafts, by path (first page of the listing). */
export async function listTaxonomyDrafts(): Promise<string[]> {
  const res = await pathLs(TAXONOMY_DRAFTS_PATH, "tenant");
  return (res.entries ?? []).filter((e) => e.kind === "document").map((e) => e.full_path);
}

/** One scheme's share of a cluster's members (op=cluster's overlap). */
export interface ClusterOverlap {
  scheme: string;
  concepts: { node_id?: string; name: string; tag?: string; share: number }[];
  unplaced: number;
}

/** op=cluster's figures of the whole tree. */
export interface ClusterOverall {
  k?: number;
  silhouette?: number;
  coverage?: number;
  found?: number[];
  kept?: number[];
  truncated?: boolean;
  levels_cut?: number;
}

/** op=cluster's answer, the parts the studio shows. */
export interface ClusterRunResult {
  lens: string;
  vectors: boolean;
  note?: string;
  corpus?: number;
  clustered?: number;
  loose?: number;
  truncated?: boolean;
  overall?: ClusterOverall;
  draft?: { path: string; document_id: string; chunks?: number };
}

/** Run op=cluster in one lens; it writes a draft unless the answer says otherwise. */
export function runTaxonomyCluster(req: { lens: string; levels?: number; name?: string }): Promise<ClusterRunResult> {
  const body: Record<string, unknown> = { op: "cluster", scope: "tenant", lens: req.lens };
  if (req.levels && req.levels > 1) body.levels = req.levels;
  if (req.name) body.name = req.name;
  return substratePost("/v1/_document", body);
}

/** An op=cluster_edit request, less op/scope/draft. */
export type ClusterEditAction =
  | { action: "merge"; from_ids: string[]; into_id: string }
  | { action: "move"; id: string; new_parent_id: string }
  | { action: "split"; id: string; k: number[] }
  | { action: "rename"; id: string; name: string; meaning?: string };

/** Edit a draft's clusters (merge, move, split, rename). */
export function taxonomyClusterEdit(draft: string, edit: ClusterEditAction): Promise<Record<string, unknown>> {
  return substratePost("/v1/_document", { op: "cluster_edit", scope: "tenant", draft, ...edit });
}

/** The raw parts of a draft the studio reads: its Markdown export with each
 *  chunk's fields, its structure, and each cluster's members (by chunk id). */
export interface TaxonomyDraftParts {
  documentId: string;
  markdown: string;
  chunks: ChunkRow[];
  members: Record<string, unknown>;
  /** Why the member lists could not be read; the tree still shows. */
  membersError?: string;
}

// A document id goes into a raw SELECT (query_chunks takes no bound arguments
// off-run), so only an id of the runtime's own shape is ever sent.
const DRAFT_ID_RE = /^[A-Za-z0-9_-]{1,128}$/;

/** Read a draft: export_md (fields ride its metadata comments), query_chunks
 *  (the hierarchy) and the side table's member lists. */
export async function loadTaxonomyDraftParts(path: string): Promise<TaxonomyDraftParts> {
  const exp = await substratePost<{ markdown: string; document_id: string }>("/v1/_document", {
    op: "export_md",
    path,
    scope: "tenant",
    include_metadata: true,
  });
  const documentId = exp.document_id;
  const [structure, members] = await Promise.all([
    documentQueryChunks(documentId, "tenant"),
    readDraftMembers(documentId),
  ]);
  return { documentId, markdown: exp.markdown, chunks: structure.chunks ?? [], ...members };
}

async function readDraftMembers(documentId: string): Promise<{ members: Record<string, unknown>; membersError?: string }> {
  if (!DRAFT_ID_RE.test(documentId)) return { members: {}, membersError: "unexpected document id" };
  try {
    const res = await substratePost<{ rows?: unknown[][] }>("/v1/_document", {
      op: "query_chunks",
      scope: "tenant",
      sql: `SELECT chunk_id, members FROM taxonomy_draft_clusters WHERE document_id = '${documentId}'`,
    });
    const out: Record<string, unknown> = {};
    for (const row of res.rows ?? []) {
      if (typeof row[0] === "string") out[row[0]] = row[1];
    }
    return { members: out };
  } catch (e) {
    return { members: {}, membersError: e instanceof Error ? e.message : String(e) };
  }
}

/** The titles of some documents of the tenant scope (documents_summary). */
export async function taxonomyDocumentTitles(ids: string[]): Promise<Record<string, string>> {
  if (ids.length === 0) return {};
  const res = await substratePost<{ documents?: { document_id: string; title: string }[] }>("/v1/_document", {
    op: "documents_summary",
    scope: "tenant",
    document_ids: ids,
  });
  return Object.fromEntries((res.documents ?? []).map((d) => [d.document_id, d.title]));
}
