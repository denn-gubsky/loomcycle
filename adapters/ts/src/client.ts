/**
 * LoomcycleClient — the single public class exported by
 * @loomcycle/client. Speaks HTTP+SSE to a running loomcycle sidecar.
 *
 * hooks-connector PR C: full Python-adapter parity + hook management.
 * 27 methods total — 26 async (run streaming, continuation, agent
 * metadata, transcript, health, users, pause/resume/state, snapshot
 * lifecycle capture / list / get / restore / delete, memory admin,
 * interruption listing + resolve, hook registration / list / delete)
 * plus one synchronous helper (exportSnapshotURL builds a URL string
 * without issuing a request).
 *
 * Construction:
 *
 *   const client = new LoomcycleClient({
 *     baseUrl: "http://127.0.0.1:8787",  // or process.env.LOOMCYCLE_BASE_URL
 *     authToken: "...",                  // or process.env.LOOMCYCLE_AUTH_TOKEN
 *   });
 *
 * Streaming methods (`runStreaming`, `continueSession`) return
 * AsyncIterable<AgentEvent>; non-streaming methods return
 * Promise<T>. Non-2xx responses throw typed errors from errors.ts
 * via fetch-helpers.ts:raiseFromResponse — see README.md for the
 * full mapping table.
 */

import type { _FetchContext } from "./fetch-helpers.js";
import { LoomcycleError } from "./errors.js";
import {
  WorkspaceAppTransport,
  WorkspaceModeError,
  type FromWorkspaceOptions,
  type WorkspaceSelf,
  type WorkspaceToolInput,
} from "./workspace.js";
import {
  authHeaders,
  authorizedFetch,
  deleteRequest,
  deleteJSON,
  jsonFetch,
  patchJSON,
  postJSON,
  putJSON,
  raiseFromCalcResponse,
  raiseFromResponse,
  raiseFromSqlResponse,
} from "./fetch-helpers.js";
import { parseSSE } from "./stream.js";
import { InteractiveSession } from "./interactive.js";
import { LoomcycleOAuth } from "./oauth.js";
import { deviceLogin } from "./device-login.js";
import {
  ClientToolHost,
  clientToolsURL,
  type ClientToolsCredential,
  type ConnectClientToolsOptions,
} from "./client-tools.js";
import type {
  ChangeFeedError,
  ChangeFeedFrame,
  ChangeFeedStatus,
  MemoryChange,
  StreamChangesOptions,
  DocumentFeedChange,
  DocumentFeedFrame,
  DocumentFeedOptions,
  DocumentFeedStatus,
  CredentialListResponse,
  CredentialMeta,
  OAuthConnectFlow,
  OAuthConnectStart,
  OAuthCredentialConfig,
  CryptoKeyEncoding,
  CryptoKeyExport,
  CryptoKeyExternal,
  CryptoKeyType,
  CryptoRequest,
  CryptoResultByOp,
  DecideRequest,
  DecideResponse,
  DecisionModelsResponse,
  CalcInput,
  CalcResult,
  SpeechOptions,
  SpeechResult,
  TranscribeOptions,
  TranscribeResult,
  SpeechInfo,
  CredentialScope,
  DirectoryInspection,
  DirectoryTenant,
  DirectoryUser,
  ErasureReport,
  ErasureResult,
  MergeSubjectsResult,
  ReviewQueueFilter,
  ReviewQueueResult,
  RuleStatementsResult,
  RevertRulingResult,
  ListRulingsResult,
  ApplyReviewPolicyResult,
  BindSubjectPrincipalResult,
  OntologyChange,
  PlanOntologyResult,
  ListOntologyReleasesResult,
  GetOntologyReleaseResult,
  DiffOntologyReleasesResult,
  OntologyJobResult,
  RefitLensMapResult,
  OntologySchemeConceptsPage,
  ApplyOntologyRollbackResult,
  MoveOntologySchemeResult,
  CreateOntologySchemeDocumentResult,
  OntologySchemeTreeResult,
  OntologyPlacementChange,
  OntologyPlacementsResult,
  AcceptOntologyChangeResult,
  Agent,
  AgentEvent,
  AgentList,
  CancelAgentResult,
  ClientOptions,
  AgentDefOverlay,
  AgentDefRowResponse,
  ContinueOptions,
  RunOverrideOptions,
  EffectiveConfigResponse,
  RunFileInput,
  RunInboxDownload,
  VolumeFileDownload,
  InboxPutResult,
  RunInputContent,
  SendRunInputOptions,
  DocumentExport,
  DocumentExportFormat,
  DocumentExportOptions,
  AgentOverridableResponse,
  RetuneRunResponse,
  RunConfigResponse,
  RunPromptResponse,
  CreateSnapshotOptions,
  EnsureCodeAgentOptions,
  EnsureCodeAgentResult,
  EnsureHookDefOptions,
  EnsureHookDefResult,
  HookDefInput,
  HookDefOverlay,
  HookDefRowResponse,
  HookDefVerifyResult,
  CreateDefOptions,
  ForkDefOptions,
  HookDefForkOverlay,
  ScheduleDefInput,
  ScheduleDefOverlay,
  ScheduleDefRowResponse,
  WebhookDefInput,
  WebhookDefOverlay,
  WebhookDefRowResponse,
  EnsureMcpServerOptions,
  EnsureMcpServerResult,
  HealthResponse,
  InterruptListResponse,
  InterruptStatus,
  ListAgentsResponse,
  ListUserAgentsOptions,
  ListWalksOptions,
  WalkStepsPage,
  StreamWalksOptions,
  WalkStreamItem,
  WalksPage,
  WalkRunsPage,
  AckChannelOptions,
  AwaitChannelsOptions,
  BroadcastChannelsOptions,
  ChannelAckResult,
  ChannelAwaitResult,
  ChannelBroadcastResult,
  ChannelDescriptor,
  ChannelPeekResult,
  ListTeamChannelsOptions,
  PeekTeamChannelOptions,
  PeekWorkspaceChannelOptions,
  WorkspaceChannelPeekResult,
  ReleaseTeamChannelOptions,
  TeamChannelPeekResult,
  TeamChannelReleaseResult,
  TeamChannelsResult,
  ChannelPublishResult,
  ChannelPurgeResult,
  ChannelReleaseResult,
  ChannelSubscribeResult,
  CreateChannelOptions,
  ListChannelsResponse,
  PeekChannelOptions,
  PublishChannelOptions,
  ReleaseChannelOptions,
  SetMemoryEntryOptions,
  SetMemoryEntryResponse,
  SubscribeChannelOptions,
  UpdateChannelOptions,
  LibraryAgentDefinition,
  LibraryListResponse,
  LibraryMcpServerDefinition,
  LibrarySkillDefinition,
  ListUsersResponse,
  UserRecord,
  CreateUserBody,
  UpdateUserBody,
  Guest,
  GuestsResponse,
  AdmitGuestBody,
  UpdateGuestBody,
  GateInvitation,
  GateInvitationsResponse,
  CreateGateInvitationBody,
  MyTenantsResponse,
  MintedUserToken,
  TokenSurface,
  UserTokenMeta,
  ListUserTokensResponse,
  UserIdentitiesResponse,
  AppSignInsResponse,
  AuthGateListResponse,
  CreateInviteBody,
  CreatedInvite,
  AuthInviteListResponse,
  CreatedPasswordReset,
  GateIdentitiesResponse,
  GateTenantStatus,
  GateUserGroupsResponse,
  GateUserGroupChange,
  RunnableAgentsResponse,
  LLMChatOptions,
  LLMChatResponse,
  LLMChatStreamItem,
  LLMEmbeddingsOptions,
  LLMEmbeddingsResponse,
  MCPServerDefRowResponse,
  MCPServerDefVerifyResult,
  MemoryEmbedStatsResponse,
  MemoryEntriesResponse,
  MemoryEntryResponse,
  MemoryPreviousResponse,
  MemoryRestoreResponse,
  MemoryBackfillResponse,
  MemoryPurgeResponse,
  MemoryReembedResponse,
  MemoryScopeIDsResponse,
  MemoryScopesResponse,
  MemorySearchInput,
  MemorySearchResponse,
  PauseResult,
  RetentionOverride,
  WalkGroup,
  ModelConfigPatch,
  ModelConfigPolicy,
  ModelConfigResult,
  ModelConfigTarget,
  ModelConfigTest,
  TenantTelemetryPolicyInput,
  TenantTelemetryResult,
  PersistentVolumesResponse,
  EphemeralVolumesResponse,
  ResolveInterruptOptions,
  ResumeResult,
  ResolverMatrix,
  CompactRunResult,
  RunTreeDeletion,
  ReplaySessionResult,
  CancelTurnResult,
  ReviewRunResult,
  CompactionOptions,
  ContextOptions,
  RunBatchOptions,
  RunBatchResult,
  RunOptions,
  ConfiguredRun,
  ConfiguredRunPatch,
  RunStateStreamItem,
  SamplingOptions,
  RuntimeStateResponse,
  SnapshotCreateResponse,
  SnapshotDescriptor,
  SnapshotEnvelope,
  SnapshotListResponse,
  SnapshotRestoreResponse,
  StreamUserRunStatesOptions,
  SubstrateToolInput,
  SubstrateToolResponse,
  CreatedTeam,
  CreateTeamOptions,
  DefNamesResponse,
  ForkTeamOptions,
  ModelAliasesResponse,
  OperatorTokenDefNamesResponse,
  ProviderModelsResponse,
  RoutingResponse,
  ScheduleListResponse,
  SchedulePauseResult,
  ScheduleRunNowResult,
  ScheduleStateView,
  ListTeamsResponse,
  PromotedTeam,
  RetiredTeam,
  TeamBreakpoints,
  TeamDefDetail,
  TeamRunDetached,
  TeamRunTarget,
  TeamVerification,
  TeamDraft,
  TeamDraftVerification,
  TeamVersionList,
  TeamDiagram,
  TeamRunResult,
  PathToolInput,
  PathToolResponse,
  DocumentToolInput,
  DocumentToolResponse,
  DocumentCopyInput,
  DocumentClusterInput,
  DocumentClusterResult,
  DocumentClusterEditInput,
  DocumentClusterEditResult,
  DocumentRestoreInput,
  DocumentRestoreResult,
  DocumentListDeletedInput,
  DocumentListDeletedResult,
  DocumentMoveInput,
  DocumentFindDuplicatesInput,
  DocumentFindDuplicatesResult,
  DocumentAnnotation,
  DocumentAnnotationLevel,
  DocumentListAnnotationsInput,
  DocumentListAnnotationsResult,
  DocumentAnnotateInput,
  DocumentTransferResult,
  HistoryToolInput,
  HistoryToolResponse,
  EvaluationSubmitInput,
  EvaluationGetInput,
  EvaluationListForRunInput,
  EvaluationListForDefInput,
  EvaluationAggregateInput,
  EvaluationInput,
  EvaluationSubmitResult,
  EvaluationRecord,
  EvaluationListForRunResult,
  EvaluationListForDefResult,
  EvaluationAggregate,
  TranscriptResponse,
  WhoamiResponse,
  UsageDimension,
  UsageBucket,
  UsageReportResponse,
  TokenLimit,
  TokenLimitsResponse,
  ConfigResponse,
  SetTokenLimitRequest,
  AclBinding,
  AclBindingListResponse,
  AclCatalog,
  AclDefInput,
  AclDefListResponse,
  AclDefNamesResponse,
  AclDefRow,
  AclRule,
  AclValidateResult,
  AuthzDecision,
  AuthzEvaluationRequest,
  AuthzEvaluationsRequest,
  AuthzEvaluationsResponse,
  AuthzExplainResponse,
  AuthzSimulateRequest,
  AuthzSimulateResponse,
  CreateAclBindingBody,
  CreateGroupBody,
  GroupDetail,
  GroupEffective,
  GroupListResponse,
  GroupMemberChange,
  GroupMemberKind,
  GroupRow,
  AppClientConfig,
  AppClientEntry,
  ClientDefInput,
  EgressRouteDefInput,
  DesignSystemDefInput,
  FontDefInput,
  OutboundWebhookDefInput,
  OutboundWebhookDefinition,
  OutboundWebhookDefRow,
  OutboundWebhookDefWriteOptions,
  ClientDefListResponse,
  ClientDefNamesResponse,
  ClientDefRecord,
  ClientDefRetireResult,
  ClientDefSecretRotation,
  ClientDefVerifyResult,
  TokenProvider,
  DeviceLoginOptions,
  DeviceLoginResult,
  ExposureState,
  ExposureList,
  ExposureLease,
  ExposureFrame,
  ExposureMembers,
  ExposureMemberInput,
  ExposureMemberKey,
  ExposureMembersSet,
  ExposureMembersRemoved,
  ExposureLeft,
  ExposureClosed,
  ExposurePersistUpdate,
  ExposurePersistResult,
  LoomcycleSql,
  SqlBatchResult,
  SqlQueryResult,
} from "./types.js";

/** samplingToWire maps the camelCase SamplingOptions to the snake_case wire
 *  object, omitting unset fields so they inherit the agent's value. */
function samplingToWire(s: SamplingOptions): Record<string, unknown> {
  const w: Record<string, unknown> = {};
  if (s.temperature !== undefined) w.temperature = s.temperature;
  if (s.topP !== undefined) w.top_p = s.topP;
  if (s.topK !== undefined) w.top_k = s.topK;
  if (s.frequencyPenalty !== undefined) w.frequency_penalty = s.frequencyPenalty;
  if (s.presencePenalty !== undefined) w.presence_penalty = s.presencePenalty;
  if (s.seed !== undefined) w.seed = s.seed;
  if (s.stop !== undefined) w.stop = s.stop;
  return w;
}

/** compactionToWire maps the camelCase CompactionOptions to the snake_case
 *  wire object, omitting unset fields so they inherit the agent's value. */
function compactionToWire(c: CompactionOptions): Record<string, unknown> {
  const w: Record<string, unknown> = {};
  if (c.enabled !== undefined) w.enabled = c.enabled;
  if (c.targetPercentage !== undefined) w.target_percentage = c.targetPercentage;
  if (c.keepLastN !== undefined) w.keep_last_n = c.keepLastN;
  if (c.keepFirst !== undefined) w.keep_first = c.keepFirst;
  if (c.autocompactAtPct !== undefined) w.autocompact_at_pct = c.autocompactAtPct;
  if (c.model !== undefined) w.model = c.model;
  return w;
}

/** contextToWire maps the camelCase ContextOptions to the snake_case `context`
 *  block the server decodes.
 *
 *  Note `autorecapAtPct` -> `autorecap_at_pct`: the wire key has no underscore
 *  after "auto", unlike compaction's `autocompact_at_pct`. The two blocks are
 *  spelled differently on the wire and a shared helper would have to special-
 *  case one of them, so they stay separate functions. */
function contextToWire(c: ContextOptions): Record<string, unknown> {
  const w: Record<string, unknown> = {};
  if (c.mode !== undefined) w.mode = c.mode;
  if (c.keepLastN !== undefined) w.keep_last_n = c.keepLastN;
  if (c.reasoning !== undefined) w.reasoning = c.reasoning;
  if (c.recapMaxChars !== undefined) w.recap_max_chars = c.recapMaxChars;
  if (c.model !== undefined) w.model = c.model;
  if (c.autorecapAtPct !== undefined) w.autorecap_at_pct = c.autorecapAtPct;
  if (c.stateSchema !== undefined) w.state_schema = c.stateSchema;
  if (c.onInvalidPatch !== undefined) w.on_invalid_patch = c.onInvalidPatch;
  if (c.maxPatchRetries !== undefined) w.max_patch_retries = c.maxPatchRetries;
  if (c.recall !== undefined) w.recall = c.recall;
  if (c.harvestToMemory !== undefined) w.harvest_to_memory = c.harvestToMemory;
  if (c.evict !== undefined) w.evict = c.evict;
  return w;
}

/** runBody builds the snake_case /v1/runs request body from RunOptions,
 *  omitting unset fields (preserves the server's nil semantics — notably
 *  `allowedHosts: null` is treated as "omit", not deny-all). Shared by
 *  runStreaming and each spawn of spawnRunBatch. `signal`/`debug` are client
 *  concerns and never sent. */
function runBody(opts: RunOptions): Record<string, unknown> {
  const body: Record<string, unknown> = {
    agent: opts.agent,
    segments: opts.segments,
  };
  if (opts.tools !== undefined) body.tools = opts.tools;
  if (opts.allowedHosts !== undefined && opts.allowedHosts !== null) {
    body.allowed_hosts = opts.allowedHosts;
  }
  if (opts.webSearchFilter !== undefined) body.web_search_filter = opts.webSearchFilter;
  if (opts.historyPreload !== undefined) body.history_preload = opts.historyPreload;
  if (opts.sessionId !== undefined) body.session_id = opts.sessionId;
  if (opts.tenantId !== undefined) body.tenant_id = opts.tenantId;
  if (opts.userId !== undefined) body.user_id = opts.userId;
  if (opts.agentId !== undefined) body.agent_id = opts.agentId;
  if (opts.userTier !== undefined) body.user_tier = opts.userTier;
  if (opts.userBearer !== undefined) body.user_bearer = opts.userBearer;
  if (opts.userCredentials !== undefined) body.user_credentials = opts.userCredentials;
  if (opts.parentContext !== undefined) body.parent_context = opts.parentContext;
  if (opts.idempotencyKey !== undefined) body.idempotency_key = opts.idempotencyKey;
  if (opts.maxWallSeconds !== undefined) body.max_wall_seconds = opts.maxWallSeconds;
  if (opts.admission !== undefined) body.admission = opts.admission;
  if (opts.retention !== undefined) body.retention = opts.retention;
  if (opts.metadata !== undefined) body.metadata = opts.metadata;
  if (opts.runTimeoutSeconds !== undefined) body.run_timeout_seconds = opts.runTimeoutSeconds;
  if (opts.reviewTtlSeconds !== undefined) body.review_ttl_seconds = opts.reviewTtlSeconds;
  if (opts.hooks !== undefined) body.hooks = opts.hooks;
  if (opts.toolHooks !== undefined) body.tool_hooks = opts.toolHooks;
  if (opts.sampling !== undefined) body.sampling = samplingToWire(opts.sampling);
  if (opts.compaction !== undefined) body.compaction = compactionToWire(opts.compaction);
  if (opts.context !== undefined) body.context = contextToWire(opts.context);
  if (opts.maxContextTokens !== undefined) body.max_context_tokens = opts.maxContextTokens;
  if (opts.promptCache !== undefined) body.prompt_cache = opts.promptCache;
  if (opts.suggestions !== undefined) body.suggestions = opts.suggestions;
  if (opts.interactive !== undefined) body.interactive = opts.interactive;
  applyOverridesToWire(body, opts);
  return body;
}

/** Serializes the RFC DC per-run overrides onto a request body.
 *
 *  One function rather than two copies of the list, because this file already
 *  serializes RunOptions field-by-field at two call sites — and a field added
 *  to the TYPE but to only one of those lists is invisible on the wire from one
 *  of them, silently. That is the shape of the bug RFC DA shipped.
 */
// The parameter is RunOverrideOptions itself, not a structural copy of its
// fields. It WAS such a copy — a second enumeration of the same list sitting in
// the signature of the function whose whole job is to be the single one — and
// adding a field to the shared interface then failed to compile here, which is
// the good outcome only because someone was looking. Typing it as the interface
// makes the list unduplicated rather than merely checked.
function applyOverridesToWire(body: Record<string, unknown>, opts: RunOverrideOptions): void {
  if (opts.model !== undefined) body.model = opts.model;
  if (opts.provider !== undefined) body.provider = opts.provider;
  if (opts.tier !== undefined) body.tier = opts.tier;
  if (opts.effort !== undefined) body.effort = opts.effort;
  if (opts.maxTokens !== undefined) body.max_tokens = opts.maxTokens;
  if (opts.maxIterations !== undefined) body.max_iterations = opts.maxIterations;
  if (opts.unboundedIterations !== undefined) body.unbounded_iterations = opts.unboundedIterations;
  if (opts.maxConcurrentChildren !== undefined) body.max_concurrent_children = opts.maxConcurrentChildren;
  if (opts.retryAttempts !== undefined) body.retry_attempts = opts.retryAttempts;
  if (opts.memoryInjectMaxTokens !== undefined) body.memory_inject_max_tokens = opts.memoryInjectMaxTokens;
  if (opts.memoryIndexMaxBytes !== undefined) body.memory_index_max_bytes = opts.memoryIndexMaxBytes;
  if (opts.injectToolGuide !== undefined) body.inject_tool_guide = opts.injectToolGuide;
  if (opts.interactive !== undefined) body.interactive = opts.interactive;
  if (opts.interactiveTtlSeconds !== undefined) body.interactive_ttl_seconds = opts.interactiveTtlSeconds;
  if (opts.wakeOnChildEnd !== undefined) body.wake_on_child_end = opts.wakeOnChildEnd;
  if (opts.interruption !== undefined) body.interruption = opts.interruption;
  if (opts.review !== undefined) body.review = opts.review;
  // Same keys on the wire as in the option (mode / name / until).
  if (opts.toolChoice !== undefined) body.tool_choice = opts.toolChoice;
  if (opts.outputFormat !== undefined) body.output_format = opts.outputFormat;
  // Same keys on the wire as in the option (queue_aware / switch_after_ms).
  if (opts.routing !== undefined) body.routing = opts.routing;
}

/** sqlRequest sends one SQL Memory call (RFC HN) and unwraps the JSON answer.
 *  Its own fetch rather than postJSON/jsonFetch because a refusal goes
 *  through raiseFromSqlResponse, which reads the route's nested error body. */
async function sqlRequest<T>(
  ctx: _FetchContext,
  scope: string,
  op: "query" | "exec" | "batch" | "schema",
  body: unknown,
  signal: AbortSignal | undefined,
): Promise<T> {
  const headers = authHeaders(ctx);
  if (body !== undefined) headers["Content-Type"] = "application/json";
  const resp = await ctx.fetchImpl(
    `${ctx.baseUrl}/v1/_memory/sql/${encodeURIComponent(scope)}/${op}`,
    {
      method: body === undefined ? "GET" : "POST",
      headers,
      body: body === undefined ? undefined : JSON.stringify(body),
      signal,
    },
  );
  if (!resp.ok) await raiseFromSqlResponse(resp);
  return (await resp.json()) as T;
}

/** sqlStatementBody is one statement on the wire: `args` only when given. */
function sqlStatementBody(s: { statement: string; args?: unknown[] }): Record<string, unknown> {
  const body: Record<string, unknown> = { statement: s.statement };
  if (s.args !== undefined) body.args = s.args;
  return body;
}

/** zipSqlRows keys each wire row by column name. defineProperty rather than
 *  assignment, so a column named `__proto__` is an own field and does not
 *  set the row's prototype. Two columns with one name: the later wins. */
function zipSqlRows(columns: string[], rows: unknown[][]): Record<string, unknown>[] {
  return rows.map((row) => {
    const obj: Record<string, unknown> = {};
    columns.forEach((c, i) => {
      Object.defineProperty(obj, c, { value: row[i], enumerable: true, writable: true, configurable: true });
    });
    return obj;
  });
}

type SqlWireQueryResult = { columns: string[]; rows: unknown[][]; truncated: boolean };

/** sqlApi builds `client.sql` over one fetch context. */
function sqlApi(ctx: _FetchContext): LoomcycleSql {
  return {
    async query<Row = Record<string, unknown>>(
      input: Parameters<LoomcycleSql["query"]>[0],
      opts?: { signal?: AbortSignal },
    ): Promise<SqlQueryResult<Row>> {
      const res = await sqlRequest<SqlWireQueryResult>(ctx, input.scope, "query", sqlStatementBody(input), opts?.signal);
      const rows = input.rows === "arrays" ? res.rows : zipSqlRows(res.columns, res.rows);
      return { columns: res.columns, rows: rows as Row[], truncated: res.truncated };
    },
    async exec(input, opts) {
      const res = await sqlRequest<{ rows_affected: number }>(
        ctx,
        input.scope,
        "exec",
        sqlStatementBody(input),
        opts?.signal,
      );
      return { rowsAffected: res.rows_affected };
    },
    async batch(input, opts) {
      const body: Record<string, unknown> = { statements: input.statements.map(sqlStatementBody) };
      if (input.readOnly !== undefined) body.read_only = input.readOnly;
      const res = await sqlRequest<{ results: Array<SqlWireQueryResult | { rows_affected: number }> }>(
        ctx,
        input.scope,
        "batch",
        body,
        opts?.signal,
      );
      return {
        results: res.results.map(
          (r): SqlBatchResult =>
            "columns" in r
              ? { columns: r.columns, rows: zipSqlRows(r.columns, r.rows), truncated: r.truncated }
              : { rowsAffected: r.rows_affected },
        ),
      };
    },
    schema(input, opts) {
      return sqlRequest(ctx, input.scope, "schema", undefined, opts?.signal);
    },
  };
}

export class LoomcycleClient {
  private ctx: _FetchContext;

  private readonly tokenProvider?: TokenProvider;
  private oauthHelper?: LoomcycleOAuth;
  private sqlHelper?: LoomcycleSql;
  private readonly rawFetch?: typeof fetch;
  /** Set only by {@link fromWorkspace}: the app address the client calls. */
  private app?: WorkspaceAppTransport;

  constructor(opts: ClientOptions = {}) {
    if (opts.authToken && opts.tokenProvider) {
      throw new TypeError("LoomcycleClient: pass authToken or tokenProvider, not both");
    }
    const fetchImpl = opts.fetch ?? fetch;
    this.rawFetch = opts.fetch;
    this.tokenProvider = opts.tokenProvider;
    this.ctx = {
      baseUrl: (opts.baseUrl ?? "http://127.0.0.1:8787").replace(/\/$/, ""),
      authToken: opts.authToken,
      // With a provider, ctx.authToken stays unset and the wrapper sets the
      // header on every request, so no method needs to know.
      fetchImpl: opts.tokenProvider ? authorizedFetch(fetchImpl, opts.tokenProvider) : fetchImpl,
    };
  }

  /** A client for a program running inside a loomcycle workspace (RFC IO):
   *  it calls loomcycle as the run that owns the workspace, through the app
   *  address in `LOOMCYCLE_API_URL`, with no token. What it may do is that
   *  run's authority narrowed by the agent's app grant; ask
   *  {@link workspaceSelf} for it.
   *
   *  `path()`, `document()` (and the methods built on it), `calc()`,
   *  `decide()`, `sql.query` and `sql.exec` work as usual; `memory()`,
   *  `file()` and `callTool()` reach the Memory and File tools and any other
   *  tool the grant names. Every other method throws
   *  {@link WorkspaceModeError} (`workspace_unsupported`) without a request.
   *  A refusal of the address throws {@link WorkspaceAppError}, a tool's own
   *  error {@link WorkspaceToolError}. Throws `workspace_address_missing`
   *  when the variable is not set.
   *
   *  `sql.query` values differ from a REST client's: they come from the
   *  Memory tool, not the SQL route's mapping, so a bigint is a JSON number
   *  (rounded past 2^53), a date an RFC 3339 instant and a json column a
   *  string. See {@link SqlQueryResult}. A SQL refusal is a
   *  {@link WorkspaceToolError} with the tool's text, not a
   *  `LoomcycleSqlError` with `code` and `sqlstate`. */
  static fromWorkspace(opts?: FromWorkspaceOptions): LoomcycleClient {
    const app = WorkspaceAppTransport.fromEnv(opts);
    const client = new LoomcycleClient({ baseUrl: app.baseUrl, fetch: app.fetchShim });
    client.app = app;
    return client;
  }

  private requireApp(method: string): WorkspaceAppTransport {
    if (!this.app) {
      throw new WorkspaceModeError(
        "workspace_only",
        `${method}() calls a tool through a workspace's app address: make the client with LoomcycleClient.fromWorkspace()`,
      );
    }
    return this.app;
  }

  /** Refuses, in workspace mode, a method that would hand the caller the
   *  base URL (a URL string, a socket, a sign-in helper): there it is the app
   *  address, a capability that must not end up in a page, a log or a
   *  redirect. */
  private refuseInWorkspace(method: string): void {
    if (this.app) {
      throw new WorkspaceModeError("workspace_unsupported", `not available to a workspace program: ${method}`);
    }
  }

  /** The Memory tool, as a model calls it (`{op: "get" | "set" | "search" |
   *  "sql_query" | …, scope, …}`), from a workspace program. Workspace only. */
  async memory(input: WorkspaceToolInput, opts?: { signal?: AbortSignal }): Promise<unknown> {
    return this.requireApp("memory").call("Memory", input, opts?.signal);
  }

  /** The File tool, as a model calls it (`{op: "ls" | "stat" | "extract" |
   *  "import" | …}`), from a workspace program. Workspace only. */
  async file(input: WorkspaceToolInput, opts?: { signal?: AbortSignal }): Promise<unknown> {
    return this.requireApp("file").call("File", input, opts?.signal);
  }

  /** Any tool the app grant names (Recall, Read, Grep, Glob, Identity,
   *  Context `op=self`, …) by its name, with the input a model's call takes.
   *  The result is the tool's JSON, or its text when it is not JSON.
   *  Workspace only. */
  async callTool(tool: string, input: WorkspaceToolInput, opts?: { signal?: AbortSignal }): Promise<unknown> {
    return this.requireApp("callTool").call(tool, input, opts?.signal);
  }

  /** What the app address lets this program do now (`GET /v1/self`): the
   *  run, the tools and ops granted, the scopes, the rate and whether the
   *  workspace may be shared. Workspace only. */
  async workspaceSelf(opts?: { signal?: AbortSignal }): Promise<WorkspaceSelf> {
    return this.requireApp("workspaceSelf").self(opts?.signal);
  }

  /** The app sign-in helper (RFC FL) for this server: same base URL and
   *  fetch, never this client's bearer. See {@link LoomcycleOAuth}. */
  get oauth(): LoomcycleOAuth {
    this.refuseInWorkspace("oauth");
    this.oauthHelper ??= new LoomcycleOAuth({ baseUrl: this.ctx.baseUrl, fetch: this.rawFetch });
    return this.oauthHelper;
  }

  /** SQL Memory off a run, as this token's principal (RFC HN): `query`,
   *  `exec`, a one-transaction `batch`, and `schema`, over the `user` or
   *  `tenant` scope. Mirrors `/v1/_memory/sql/{scope}/…`. Bind every value
   *  through `args` (`$1…` on Postgres, `?` on SQLite), never into the
   *  statement text. A refusal throws {@link LoomcycleSqlError} with `code`,
   *  `sqlstate` and, for a batch, `statementIndex`. */
  get sql(): LoomcycleSql {
    this.sqlHelper ??= sqlApi(this.ctx);
    return this.sqlHelper;
  }

  // ---- Run lifecycle ----

  /**
   * Run an agent and stream events. Returns AsyncIterable<AgentEvent>;
   * the iterator completes when the server closes the SSE stream.
   *
   * Errors during the run surface as `{ type: "error", error }` events;
   * only transport / HTTP-level failures throw — and those throw typed
   * errors (e.g. AuthError for 401, BackpressureError for 429).
   *
   * **Blocking semantics.** This iterator is alive for the FULL
   * duration of the run — typically seconds, occasionally minutes for
   * long tool chains. Callers that need fire-and-forget completion
   * notifications (n8n's worker model, dashboards that don't want to
   * hold a connection per active run) should subscribe to
   * {@link LoomcycleClient.streamUserRunStates} instead, which yields
   * one terminal-state frame per completed run without holding the
   * run's stream open.
   *
   * v0.9.x — pass `opts.debug = true` to emit synthetic
   * `{ type: "_meta", meta_subtype: "stream_open" | "stream_close" }`
   * events around the real frames. Silent (default) when omitted.
   */
  async *runStreaming(opts: RunOptions): AsyncIterable<AgentEvent> {
    yield* this.streamSSE("/v1/runs", runBody(opts), opts.signal, opts.debug);
  }

  /**
   * Continue an existing session with a new run. The session's prior
   * transcript is replayed into the model's context server-side;
   * this iterator yields only the NEW events from the continuation.
   *
   * Raises SessionNotFoundError when sessionId is unknown,
   * SessionBusyError when another request is in flight on the same
   * session.
   *
   * **Blocking semantics.** Same as {@link LoomcycleClient.runStreaming} —
   * the iterator stays alive for the duration of the new run. For
   * async fire-and-forget completion patterns, see
   * {@link LoomcycleClient.streamUserRunStates}.
   *
   * v0.9.x — pass `opts.debug = true` for synthetic
   * `_meta` open/close events.
   */
  async *continueSession(opts: ContinueOptions): AsyncIterable<AgentEvent> {
    const body: Record<string, unknown> = {
      segments: opts.segments,
    };
    if (opts.tools !== undefined) body.tools = opts.tools;
    if (opts.allowedHosts !== undefined && opts.allowedHosts !== null) {
      body.allowed_hosts = opts.allowedHosts;
    }
    if (opts.webSearchFilter !== undefined) body.web_search_filter = opts.webSearchFilter;
    if (opts.agentId !== undefined) body.agent_id = opts.agentId;
    if (opts.userTier !== undefined) body.user_tier = opts.userTier;
    if (opts.userBearer !== undefined) body.user_bearer = opts.userBearer;
    if (opts.userCredentials !== undefined) body.user_credentials = opts.userCredentials;
    if (opts.parentContext !== undefined) body.parent_context = opts.parentContext;
    if (opts.metadata !== undefined) body.metadata = opts.metadata;
    if (opts.runTimeoutSeconds !== undefined) body.run_timeout_seconds = opts.runTimeoutSeconds;
    if (opts.reviewTtlSeconds !== undefined) body.review_ttl_seconds = opts.reviewTtlSeconds;
    if (opts.hooks !== undefined) body.hooks = opts.hooks;
    if (opts.toolHooks !== undefined) body.tool_hooks = opts.toolHooks;
    if (opts.sampling !== undefined) body.sampling = samplingToWire(opts.sampling);
    if (opts.compaction !== undefined) body.compaction = compactionToWire(opts.compaction);
    if (opts.context !== undefined) body.context = contextToWire(opts.context);
    if (opts.maxContextTokens !== undefined) body.max_context_tokens = opts.maxContextTokens;
    if (opts.promptCache !== undefined) body.prompt_cache = opts.promptCache;
    if (opts.suggestions !== undefined) body.suggestions = opts.suggestions;
    if (opts.interactive !== undefined) body.interactive = opts.interactive;
    applyOverridesToWire(body, opts);
    yield* this.streamSSE(
      `/v1/sessions/${encodeURIComponent(opts.sessionId)}/messages`,
      body,
      opts.signal,
      opts.debug,
    );
  }

  /** Push an operator steering message into a LIVE interactive run (RFC AI).
   *  Mirrors `POST /v1/runs/{run_id}/input`. The run must be in-flight —
   *  parked at end_turn awaiting input, or mid-turn (the message is drained
   *  at the next iteration boundary). Does NOT open a stream; the operator's
   *  turn + the model's response arrive on the run's OWN event stream
   *  (the open `runStreaming` iterator, or a `streamRunByID` re-attach).
   *  Returns `{ run_id, delivered }`.
   *
   *  A message that reaches a run before it finishes is answered: one sent
   *  while a non-interactive run writes its final answer makes the run take
   *  one more turn, and that turn's answer is the run's result. Once the run
   *  has finished, a message is refused as not in flight
   *  ({@link NotFoundError}, 404) rather than accepted and never read. A run
   *  of yours that is queued, or still starting, refuses it with a 409 whose
   *  `code` is `run_queued` (`retryable` is true): nothing was delivered, send
   *  it again once the run has started.
   *
   *  Raises {@link UnavailableError} (503, steering off / no run),
   *  {@link AuthError} (401). A full steer queue surfaces as a 429.
   *
   *  `text` may instead be the turn as content blocks (RFC HE):
   *  `trusted-text` and `untrusted-block`, each untrusted-block fenced as one
   *  in a run's prompt is — e.g. a file the person attached, as kind
   *  `attached_file`. Sent as `content`; a server from before RFC HE ignores the
   *  field and refuses the turn as having no text (422). An `image` block is
   *  refused (422).
   *
   *  RFC IS: `suggestionUsed` says the turn is the suggestion the run showed
   *  (`prompt_suggestion`), which resets the server's unused-suggestion
   *  throttle; `skipSuggestion` asks for none at the next park. */
  async sendRunInput(
    runId: string,
    text: string | RunInputContent[],
    opts?: SendRunInputOptions,
  ): Promise<{ run_id: string; delivered: boolean }> {
    const body: Record<string, unknown> = typeof text === "string" ? { text } : { content: text };
    if (opts?.suggestionUsed) body.suggestion_used = true;
    if (opts?.skipSuggestion) body.skip_suggestion = true;
    if (opts?.overrides) {
      // The wire nests these under `overrides` on THIS endpoint (unlike the flat
      // fields on /v1/runs), because the request's other job is sending a turn
      // and the group needs a name.
      const o: Record<string, unknown> = {};
      applyOverridesToWire(o, opts.overrides);
      if (Object.keys(o).length > 0) body.overrides = o;
    }
    return postJSON<{ run_id: string; delivered: boolean }>(
      this.ctx,
      `/v1/runs/${encodeURIComponent(runId)}/input`,
      body,
      opts,
    );
  }

  /** Change a run's settings WITHOUT sending it a turn. Mirrors
   *  `POST /v1/runs/{run_id}/retune`.
   *
   *  Use this to retune a PARKED chat — switch it to a different model, raise
   *  its iteration bound — when you do not also want a message in the
   *  transcript. `sendRunInput(runId, text, { overrides })` is the other half:
   *  retune and speak in one atomic call.
   *
   *  The overrides select WITHIN what the agent's definition already allows and
   *  cannot widen it; an override the definition forbids is REFUSED here rather
   *  than silently dropped, so a rejected retune is visible at the call. A
   *  member of a team walk refuses `interactive`, `wakeOnChildEnd` and `review`
   *  set to true (400): it cannot be parked for input, and its walk decides
   *  what is held — arm `"<state>:review"` with `setRunBreakpoints`.
   *
   *  A member of a team walk parks with `interactive: true` and its walk
   *  waits; `interactive: false` releases it, and the walk goes on with its
   *  last answer. It refuses `wakeOnChildEnd` and `review` set to true (400):
   *  its walk decides what is held — arm `"<state>:review"` with
   *  `setRunBreakpoints`.
   *
   *  Raises {@link NotFoundError} (404, no in-flight run — which is also what a
   *  run belonging to another tenant returns, deliberately), a 409 with `code`
   *  `run_queued` while the run has not started (`retryable`), and 422 when no
   *  override is supplied at all. */
  async retuneRun(
    runId: string,
    overrides: RunOverrideOptions,
    opts?: { signal?: AbortSignal },
  ): Promise<RetuneRunResponse> {
    const body: Record<string, unknown> = {};
    applyOverridesToWire(body, overrides);
    return postJSON<RetuneRunResponse>(
      this.ctx,
      `/v1/runs/${encodeURIComponent(runId)}/retune`,
      body,
      opts,
    );
  }

  /** Read a run's own stored overrides. Mirrors `GET /v1/runs/{run_id}/config`.
   *
   *  This is what the RUN overrides, not what it will effectively use: a field
   *  absent from `config` means "this run does not override it", and the
   *  definition, the tier or a driver still decides. {@link getEffectiveConfig}
   *  is the resolved view.
   *
   *  A run that was never retuned answers with an empty `config` — "this run
   *  overrides nothing" is an answer, not a 404.
   *
   *  Raises {@link NotFoundError} (404), which is also what a run belonging to
   *  another tenant returns — deliberately, so the gate is not an existence
   *  oracle for run ids that are not secrets. */
  async getRunConfig(
    runId: string,
    opts?: { signal?: AbortSignal },
  ): Promise<RunConfigResponse> {
    return jsonFetch<RunConfigResponse>(
      this.ctx,
      `/v1/runs/${encodeURIComponent(runId)}/config`,
      opts,
    );
  }

  /** Read the prompt a run's first model call received (RFC DI). Mirrors
   *  `GET /v1/runs/{run_id}/prompt`. Recorded when the model was called, not
   *  re-derived now, so it is what the model saw even if a document or memory
   *  it quoted has changed since.
   *
   *  Raises {@link NotFoundError} (404) for an unknown run and for another
   *  tenant's run alike, and also — with code `no_prompt_snapshot` — for a run
   *  that never reached a model call or predates prompt snapshots. */
  /** Create a run WITHOUT starting it (RFC DI): a configured run holds its
   *  request, runs nothing and takes no slot until
   *  {@link LoomcycleClient.startConfiguredRun}. It is validated now exactly as
   *  a run would be; admission and the budget check happen at start. It never
   *  stores a secret — pass `userBearer` / `userCredentials` to the start. */
  async createConfiguredRun(
    opts: Omit<RunOptions, "userBearer" | "userCredentials" | "sessionId" | "debug">,
  ): Promise<ConfiguredRun> {
    const body = runBody(opts as RunOptions);
    body.start = false;
    return postJSON<ConfiguredRun>(this.ctx, "/v1/runs", body, { signal: opts.signal });
  }

  /** Replace fields of a configured run's request. Set fields replace the
   *  draft's; `remove` names wire fields (snake_case, e.g. `"sampling"`) to
   *  drop. The agent, the identity and secrets cannot be changed. Refused
   *  (409) once the run has started. */
  async updateConfiguredRun(
    runId: string,
    patch: ConfiguredRunPatch,
    opts?: { remove?: string[]; signal?: AbortSignal },
  ): Promise<ConfiguredRun> {
    // runBody serializes only the fields that are set, so a partial patch
    // stays partial on the wire.
    const body = runBody(patch as RunOptions);
    delete body.agent;
    for (const k of opts?.remove ?? []) body[k] = null;
    return patchJSON<ConfiguredRun>(
      this.ctx,
      `/v1/runs/${encodeURIComponent(runId)}`,
      body,
      { signal: opts?.signal },
    );
  }

  /** Start a configured run and stream it, exactly as
   *  {@link LoomcycleClient.runStreaming} streams a new one. Admission happens
   *  here: a refusal (429 / 503) throws before any event and leaves the run
   *  configured, to be started again later. Secrets the draft never stored
   *  are passed here. */
  async *startConfiguredRun(
    runId: string,
    opts?: { userBearer?: string; userCredentials?: Record<string, string>; signal?: AbortSignal; debug?: boolean },
  ): AsyncIterable<AgentEvent> {
    const body: Record<string, unknown> = {};
    if (opts?.userBearer !== undefined) body.user_bearer = opts.userBearer;
    if (opts?.userCredentials !== undefined) body.user_credentials = opts.userCredentials;
    yield* this.streamSSE(`/v1/runs/${encodeURIComponent(runId)}/start`, body, opts?.signal, opts?.debug);
  }

  /** Discard a configured run and its session. A live run is not discarded —
   *  cancel it instead. */
  async deleteConfiguredRun(runId: string, opts?: { signal?: AbortSignal }): Promise<void> {
    await deleteRequest(this.ctx, `/v1/runs/${encodeURIComponent(runId)}`, opts);
  }

  async getRunPrompt(
    runId: string,
    opts?: { signal?: AbortSignal },
  ): Promise<RunPromptResponse> {
    return jsonFetch<RunPromptResponse>(
      this.ctx,
      `/v1/runs/${encodeURIComponent(runId)}/prompt`,
      opts,
    );
  }

  /** Read what a run will ACTUALLY use, field by field, with the layer that
   *  decided each. Mirrors `GET /v1/runs/{run_id}/effective-config`.
   *
   *  Nothing else assembles this: a definition is a sparse overlay, the tier and
   *  driver defaults are published nowhere else, and a field no layer set
   *  resolves later somewhere the caller cannot see. The `source` on each field
   *  is the point — `max_iterations: 16` cannot tell a deliberate setting from a
   *  default nobody chose, and those call for opposite actions.
   *
   *  Keys are wire names (`max_tokens`, not `maxTokens`), so the result joins
   *  directly against a definition from the library endpoints.
   *
   *  Raises {@link NotFoundError} (404) for an unknown or cross-tenant run. */
  async getEffectiveConfig(
    runId: string,
    opts?: { signal?: AbortSignal },
  ): Promise<EffectiveConfigResponse> {
    return jsonFetch<EffectiveConfigResponse>(
      this.ctx,
      `/v1/runs/${encodeURIComponent(runId)}/effective-config`,
      opts,
    );
  }

  /** Run one File-tool op on a run's inbox from outside the run — the files the
   *  run's tools returned. Mirrors `POST /v1/runs/{run_id}/file`, the HTTP twin
   *  of the MCP `file` tool. Ops: stat, ls, extract, import, keep, rm, clear.
   *  The response is the op's own JSON (narrow as needed).
   *
   *  Needs `runs:read`, and works on any run you can read; another tenant's run
   *  is an opaque {@link NotFoundError}. extract, keep, rm and clear write, so
   *  they need the run's owner or an admin — a tenant operator counts as one
   *  for its own tenant's runs; anyone else gets a
   *  {@link SubstrateToolRefusedError}, as does a refused op. */
  async runFile<T = unknown>(
    runId: string,
    input: RunFileInput,
    opts?: { signal?: AbortSignal },
  ): Promise<T> {
    return postJSON<T>(this.ctx, `/v1/runs/${encodeURIComponent(runId)}/file`, input, opts);
  }

  /** Download one file of a run's inbox. Mirrors
   *  `GET /v1/runs/{run_id}/inbox/{path}` (HEAD with `head: true`). `path` is
   *  relative to the inbox root (`documents/a.pdf`) or a reference
   *  (`volume:inbox:documents/a.pdf`).
   *
   *  Any reader of the run may download (`runs:read`). `range` is sent as the
   *  Range header (`bytes=0-1023`). A one-shot run's inbox is deleted when the
   *  run ends, so its file is then a {@link NotFoundError}, like a missing file,
   *  run, or another tenant's run. An interactive run's inbox is its chat's: its
   *  files stay downloadable through any run of the session, ended or not,
   *  until the session is deleted or idle past the server's
   *  `LOOMCYCLE_FILE_SESSION_INBOX_TTL`. A chat file another server of the
   *  deployment received is a {@link NotFoundError} whose code is
   *  `received_elsewhere`. */
  async downloadRunInboxFile(
    runId: string,
    path: string,
    opts?: { range?: string; head?: boolean; signal?: AbortSignal },
  ): Promise<RunInboxDownload> {
    const rel = path.replace(/^volume:inbox:/, "");
    return this.fetchDownload(`/v1/runs/${encodeURIComponent(runId)}/inbox/`, rel, opts);
  }

  /** Download one file of a named volume, after the run that wrote it has
   *  ended (RFC HS). Mirrors `GET /v1/volumes/{volume}/files/{path}` (HEAD
   *  with `head: true`). `path` is relative to the volume's root
   *  (`board/minutes.pdf`) or the volume reference the File tool and the
   *  `file_stored` event name (`volume:docs:board/minutes.pdf`).
   *
   *  The volume is a dynamic volume of your tenant, or a static one the
   *  operator opened with `downloads: true`. Only the file's writer (the user
   *  whose run kept, copied or rendered it there, or who uploaded it) and
   *  operators may download it; for anyone else — another user, another
   *  tenant, a volume your access rules deny — it is a {@link NotFoundError},
   *  the same as a missing file. Needs `runs:read`; a token limited to certain
   *  agents also needs the `volume_files` surface (a 403 `restricted_token`
   *  otherwise). `range` is sent as the Range header (`bytes=0-1023`). */
  async downloadVolumeFile(
    volume: string,
    path: string,
    opts?: { range?: string; head?: boolean; signal?: AbortSignal },
  ): Promise<VolumeFileDownload> {
    const prefix = `volume:${volume}:`;
    const rel = path.startsWith(prefix) ? path.slice(prefix.length) : path;
    return this.fetchDownload(`/v1/volumes/${encodeURIComponent(volume)}/files/`, rel, opts);
  }

  /** GET (or HEAD) a file download route: base + rel, each segment of rel
   *  encoded. Both file downloads answer with the same headers. */
  private async fetchDownload(
    base: string,
    rel: string,
    opts?: { range?: string; head?: boolean; signal?: AbortSignal },
  ): Promise<RunInboxDownload> {
    const encoded = rel.split("/").map(encodeURIComponent).join("/");
    const headers: Record<string, string> = {};
    if (this.ctx.authToken) headers.Authorization = `Bearer ${this.ctx.authToken}`;
    if (opts?.range) headers.Range = opts.range;
    const resp = await this.ctx.fetchImpl(`${this.ctx.baseUrl}${base}${encoded}`, {
      method: opts?.head ? "HEAD" : "GET",
      headers,
      signal: opts?.signal,
    });
    if (!resp.ok) {
      await raiseFromResponse(resp);
    }
    const bytes = opts?.head ? new Uint8Array() : new Uint8Array(await resp.arrayBuffer());
    return {
      bytes,
      status: resp.status,
      contentType: resp.headers.get("Content-Type") ?? "",
      filename: dispositionFilename(resp.headers.get("Content-Disposition")) ?? rel.split("/").pop() ?? "",
      sha256: resp.headers.get("X-Loomcycle-SHA256") ?? "",
      origin: resp.headers.get("X-Loomcycle-Origin") ?? "",
      headers: resp.headers,
    };
  }

  /** Put a file into the inbox of a run you own (RFC HE F1). Mirrors
   *  `PUT /v1/runs/{run_id}/inbox/{name}`: the raw bytes as the body, the
   *  type as Content-Type. The agent then reads it with the File tool by the
   *  returned `ref`, as it reads a file a tool returned; its record says
   *  `origin: "client"` and who put it.
   *
   *  Only the run's owner or an admin, and only while the run is live:
   *  another user's run is a {@link NotFoundError}, an ended run a 409
   *  (`run_not_live`), a run served by another server a 503
   *  (`run_elsewhere`). Over the client put cap (`client_put_max_bytes`) or
   *  the inbox quota (`inbox_full`) is a 413, and nothing is kept. A token
   *  limited to certain agents needs the `inbox_put` surface (a 403
   *  `restricted_token` otherwise). */
  async putInboxFile(
    runId: string,
    name: string,
    data: Blob | Uint8Array | ArrayBuffer,
    opts?: { contentType?: string; signal?: AbortSignal },
  ): Promise<InboxPutResult> {
    const type = opts?.contentType ?? (data instanceof Blob ? data.type : "");
    const headers: Record<string, string> = { Accept: "application/json" };
    if (type) headers["Content-Type"] = type;
    if (this.ctx.authToken) headers.Authorization = `Bearer ${this.ctx.authToken}`;
    const resp = await this.ctx.fetchImpl(
      `${this.ctx.baseUrl}/v1/runs/${encodeURIComponent(runId)}/inbox/${encodeURIComponent(name)}`,
      { method: "PUT", headers, body: data as BodyInit, signal: opts?.signal },
    );
    if (!resp.ok) {
      await raiseFromResponse(resp);
    }
    return (await resp.json()) as InboxPutResult;
  }

  /** Which per-run overrides a run of `name` may set, for this caller — what a
   *  run form needs before it sends anything. Mirrors
   *  `GET /v1/_agentdef/{name}/overridable`.
   *
   *  Folds the agent's `allow_overrides` with the caller's token overrides
   *  policy, through the same checks the run path refuses with; a refused field
   *  names which (`reason`). Overridable fields carry what the run path then
   *  accepts: `narrow_only`, `max`, and `values` for a closed set.
   *
   *  `substrate:tenant` (a non-isolated member too). A token limited to certain
   *  agents may ask about those agents only. Raises {@link AgentNotFoundError}
   *  (404) for an unknown or another tenant's agent, and a 403
   *  `agent_not_allowed` for an agent outside the token's allowlist. */
  async getAgentOverridable(
    name: string,
    opts?: {
      /** Admin-only tenant focus (?tenant=); ignored for a tenant principal. */
      tenant?: string;
      signal?: AbortSignal;
    },
  ): Promise<AgentOverridableResponse> {
    const q = opts?.tenant ? `?tenant=${encodeURIComponent(opts.tenant)}` : "";
    return jsonFetch<AgentOverridableResponse>(
      this.ctx,
      `/v1/_agentdef/${encodeURIComponent(name)}/overridable${q}`,
      opts,
    );
  }

  /** Re-attach to a run's event stream by `run_id` (RFC AI), replaying from
   *  `fromSeq` (default 0) then live-tailing — the gRPC-free twin of the Web
   *  UI's resume-in-terminal. Mirrors `GET /v1/runs/{run_id}/stream`. The
   *  operator's own prior turns are replayed as `steer` events
   *  (`user_input.source === "replay"`), so a cold client — e.g. resuming on
   *  another device — reconstructs the whole conversation. A PARKED
   *  interactive run keeps streaming until it ends or `signal` aborts; a
   *  disconnect does NOT stop the run.
   *
   *  The first frame is an `agent` side-channel carrying the run's
   *  agent_id / session_id (for `sendRunInput` / `cancelAgent`). */
  async *streamRunByID(
    runId: string,
    opts?: { fromSeq?: number; signal?: AbortSignal },
  ): AsyncIterable<AgentEvent> {
    const q = opts?.fromSeq ? `?from_seq=${opts.fromSeq}` : "";
    yield* this.streamSSEGet(
      `/v1/runs/${encodeURIComponent(runId)}/stream${q}`,
      opts?.signal,
    );
  }

  /** Start a high-level INTERACTIVE session (RFC AI) — the ergonomic driver
   *  for a persistent run you converse with turn by turn. Starts an
   *  `interactive` run and returns an {@link InteractiveSession} whose
   *  `events()` you iterate and whose `send()` / `cancel()` steer it. See
   *  {@link InteractiveSession}. For the raw primitives, use
   *  {@link LoomcycleClient.runStreaming} with `interactive: true` +
   *  {@link LoomcycleClient.sendRunInput}. */
  interactiveSession(opts: Omit<RunOptions, "interactive">): InteractiveSession {
    const source = this.runStreaming({ ...opts, interactive: true });
    return new InteractiveSession(source, {
      sendRunInput: (rid, t, o) => this.sendRunInput(rid, t, o),
      retuneRun: (rid, ov) => this.retuneRun(rid, ov),
      cancelAgent: (aid) => this.cancelAgent(aid),
    });
  }

  /** Re-attach to a detached interactive run by `run_id` as a high-level
   *  {@link InteractiveSession} — e.g. resuming on another device. The run_id
   *  is known up front, so `send()` works immediately. Replays the
   *  conversation (incl. the operator's prior turns, RFC AI) then live-tails. */
  attachInteractiveSession(
    runId: string,
    opts?: { fromSeq?: number; signal?: AbortSignal },
  ): InteractiveSession {
    const source = this.streamRunByID(runId, opts);
    const session = new InteractiveSession(source, {
      sendRunInput: (rid, t, o) => this.sendRunInput(rid, t, o),
      retuneRun: (rid, ov) => this.retuneRun(rid, ov),
      cancelAgent: (aid) => this.cancelAgent(aid),
    });
    session.runId = runId;
    return session;
  }

  /**
   * Spawn N fresh runs concurrently in ONE call (RFC Y external fan-out) and
   * resolve once they ALL settle, returning the combined index-aligned
   * envelope. A per-child failure is captured in that child's result
   * (`status` + `error`) and never rejects the batch. Prefer this over firing
   * N parallel {@link LoomcycleClient.runStreaming} calls.
   *
   * Each spawn is a fresh run (its `sessionId` is ignored). Capped at 32 —
   * an over-cap batch rejects with InvalidArgumentError.
   *
   * Blocking by default: resolves only when the slowest child finishes (or
   * `timeoutMs` elapses). With `mode: "detach"` it resolves once every child
   * has started or queued — each with `status: "running"` (or `"queued"` while
   * it waits for a run slot; it starts by itself when one frees) and its
   * `run_id` — and the runs go on; read one with
   * {@link LoomcycleClient.getRun}. Mirrors
   * POST /v1/runs:batch.
   */
  async spawnRunBatch(opts: RunBatchOptions): Promise<RunBatchResult> {
    const body: Record<string, unknown> = {
      spawns: opts.spawns.map(runBody),
    };
    if (opts.mode !== undefined) body.mode = opts.mode;
    if (opts.timeoutMs !== undefined) body.timeout_ms = opts.timeoutMs;
    return postJSON<RunBatchResult>(this.ctx, "/v1/runs:batch", body, {
      signal: opts.signal,
    });
  }

  /**
   * Compact a run's conversation: summarize the history to free context and
   * continue from the summary. Targets the run by `runId`. A live run must be
   * PARKED (awaiting input) — a mid-turn run rejects (RunBusyError / 409), and
   * so does one that has not started (409, code `run_queued`).
   * Returns `{ compacted, before_tokens, after_tokens, applied }`, where
   * `applied` is "live", "marker", or "noop". Mirrors
   * POST /v1/runs/{run_id}/compact.
   */
  /**
   * List the subjects with activity in a tenant (loomcycle v1.46.0+).
   *
   * A "user" here is DERIVED from run activity, not a stored record — there is no
   * create or update, and removing a subject's footprint is
   * {@link erasureExecute}.
   */
  async directoryUsers(
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<{ users: DirectoryUser[] }> {
    const q = opts?.tenant !== undefined
      ? `?tenant=${encodeURIComponent(opts.tenant)}`
      : "";
    return jsonFetch<{ users: DirectoryUser[] }>(this.ctx, `/v1/_users${q}`, opts);
  }

  /**
   * Aggregate one subject's activity, chats, memory, documents, budget and usage
   * in a single call (loomcycle v1.46.0+).
   *
   * An admin token MUST pass `tenant` — a subject id is only unique within one, so
   * the server refuses rather than guessing (`""` selects the default tenant on a
   * single-tenant install). A tenant-scoped principal is confined regardless.
   */
  async directoryInspect(
    subject: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<DirectoryInspection> {
    const q = opts?.tenant !== undefined
      ? `?tenant=${encodeURIComponent(opts.tenant)}`
      : "";
    return jsonFetch<DirectoryInspection>(
      this.ctx,
      `/v1/_users/${encodeURIComponent(subject)}${q}`,
      opts,
    );
  }

  /**
   * Enumerate tenants with derived counts (loomcycle v1.46.0+). **Requires an
   * operator-admin token** — the list of tenants is itself cross-tenant
   * information, so a scoped token is refused rather than given a filtered list.
   *
   * Derived from runs: a tenant that has never started a run does not appear, so
   * an empty list means no ACTIVITY, not no tenants.
   */
  async directoryTenants(
    opts?: { signal?: AbortSignal },
  ): Promise<{ tenants: DirectoryTenant[]; notes?: string[] }> {
    return jsonFetch<{ tenants: DirectoryTenant[]; notes?: string[] }>(
      this.ctx,
      "/v1/_tenants",
      opts,
    );
  }

  /**
   * Report what this deployment holds about one SUBJECT, in three tiers
   * separated by what they guarantee (RFC BL P5). Read-only.
   *
   * `tenant` is optional and honored only for an admin token; a tenant-scoped
   * principal is confined to its own tenant regardless. An admin MUST pass it —
   * a subject id is only unique within one tenant, so the server refuses rather
   * than guessing (pass `""` for the default tenant on a single-tenant install).
   */
  async erasureReport(
    subject: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<ErasureReport> {
    const q = new URLSearchParams({ subject });
    if (opts?.tenant !== undefined) q.set("tenant", opts.tenant);
    return jsonFetch<ErasureReport>(this.ctx, `/v1/_erasure?${q}`, opts);
  }

  /**
   * Erase tiers 1 and 2 for a SUBJECT, reporting what could not be reached.
   *
   * DEFAULTS TO A DRY RUN. `dryRun` defaults to true and a live run additionally
   * requires `confirm` to equal `subject`; omitting either deletes nothing.
   *
   * IMPORTANT: tier-3 residue is traceable only through the subject's chats,
   * which a live run deletes — so a report afterwards shows `rows: 0` while
   * those facts remain. The returned object is the ONLY durable record of what
   * was not reached; persist it.
   */
  async erasureExecute(
    subject: string,
    opts?: {
      dryRun?: boolean;
      confirm?: string;
      tenant?: string;
      signal?: AbortSignal;
    },
  ): Promise<ErasureResult> {
    const body: Record<string, unknown> = { subject };
    // Sent explicitly rather than relying on the server default, so a caller
    // reading this code sees which mode the request is in.
    body.dry_run = opts?.dryRun ?? true;
    if (opts?.confirm !== undefined) body.confirm = opts.confirm;
    const q = opts?.tenant !== undefined
      ? `?tenant=${encodeURIComponent(opts.tenant)}`
      : "";
    return postJSON<ErasureResult>(this.ctx, `/v1/_erasure${q}`, body, opts);
  }

  /**
   * Fold one subject of the tenant ontology (`duplicate`) into another
   * (`survivor`), each named by its document id or natural key
   * (`person:ada-lovelace`). Mirrors POST /v1/_ontology/subjects/merge.
   *
   * In one transaction the duplicate's facts move under the survivor, every
   * statement about the duplicate is copied onto the survivor (the original
   * expired as merged, never deleted), and the duplicate stays as a retired
   * document recording where it went (`fields.merged_into`, status `merged`).
   * A `merged` event then goes to the tenant's memory/subjects channel, unless
   * the caller's access-control rules hide part of the tenant's documents —
   * `not_announced` then says why. A user the duplicate is bound to is bound to
   * the survivor instead; a survivor bound to a different user refuses the
   * merge (`principal_conflict`).
   *
   * For an admin or a tenant operator only. `tenant` is honored only for an
   * admin token. A refusal throws with the server's code: `same_subject`,
   * `not_a_subject`, `subject_not_in_scope`, `already_merged`,
   * `principal_conflict`, `forbidden`.
   */
  async mergeSubjects(
    duplicate: string,
    survivor: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<MergeSubjectsResult> {
    const q = opts?.tenant !== undefined
      ? `?tenant=${encodeURIComponent(opts.tenant)}`
      : "";
    return postJSON<MergeSubjectsResult>(
      this.ctx,
      `/v1/_ontology/subjects/merge${q}`,
      { duplicate, survivor },
      opts,
    );
  }

  /**
   * Bind a subject of the tenant ontology to the user it stands for, or clear
   * the binding with `principal: ""`. `subject` is the subject's document id,
   * root chunk id or natural key; `principal` a user's subject id, registered
   * in the tenant (any status). Mirrors POST /v1/_ontology/subjects/principal.
   *
   * Erasing that user then finds the subject: the erasure reports it, clears
   * the binding and announces `erased`; the subject itself is never deleted.
   * One user per subject (clear before rebinding) and one subject per user.
   *
   * For an admin or a tenant operator only. `tenant` is honored only for an
   * admin token. A refusal throws with the server's code: `subject_not_found`,
   * `not_a_subject`, `binding_conflict` (naming the subject that holds the
   * binding), `principal_not_found`, `forbidden`, `invalid_request`,
   * `unavailable`.
   */
  async bindSubjectPrincipal(
    subject: string,
    principal: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<BindSubjectPrincipalResult> {
    const q = opts?.tenant !== undefined
      ? `?tenant=${encodeURIComponent(opts.tenant)}`
      : "";
    return postJSON<BindSubjectPrincipalResult>(
      this.ctx,
      `/v1/_ontology/subjects/principal${q}`,
      { subject, principal },
      opts,
    );
  }

  /**
   * Say what changes to the tenant ontology's entries would do before any is
   * made; writes nothing. Mirrors POST /v1/_ontology/plan. `changes` is 1 to
   * 50 of `{op, entry, name?, parent?, body?}`: retire, rename (needs `name`),
   * move (needs `parent`), edit (needs `body`) or delete, each `entry` a chunk
   * id of the ontology.
   *
   * Per change: the entry, a risk (`destroys`, `stales`, `none`), the count of
   * each kind of dependent across the tenant scope and every user and agent
   * scope of the tenant, the subtree that goes with it, and notes. Also the
   * ontology's issues as it would read after the changes and the fingerprint of
   * the ontology the plan was computed against.
   *
   * With `runQuestions` the plan also runs the competency questions (the
   * ontology's Questions section) against the tenant scope as it stands, the
   * planned retires and deletes counted against their sources, and the result
   * carries `questions` ({@link OntologyQuestionsRun}); `changes` may then be
   * empty, a plan of the ontology as it stands. Nothing is stored.
   *
   * For an admin or a tenant operator only. `tenant` is honored only for an
   * admin token. A refusal throws with the server's code: `invalid_body` (over
   * 64 KiB), `invalid_request`, `entry_not_found`, `forbidden`, `unavailable`.
   */
  async planOntology(
    changes: OntologyChange[],
    opts?: { tenant?: string; runQuestions?: boolean; signal?: AbortSignal },
  ): Promise<PlanOntologyResult> {
    const q = opts?.tenant !== undefined
      ? `?tenant=${encodeURIComponent(opts.tenant)}`
      : "";
    const body: Record<string, unknown> = { changes };
    if (opts?.runQuestions) body.run_questions = true;
    return postJSON<PlanOntologyResult>(
      this.ctx,
      `/v1/_ontology/plan${q}`,
      body,
      opts,
    );
  }

  /**
   * Accept an open change or retire proposal of the tenant ontology: the
   * change it carries is applied to the entry it names through the
   * ontology's own guards. Pass `planFingerprint`, the fingerprint of a plan
   * of `{op: "proposal", id: chunkId}` ({@link planOntology}), when that plan
   * classes the change `destroys` or `stales`. Mirrors POST
   * /v1/_ontology/proposals with action `accept`, and the gRPC
   * AcceptOntologyChange RPC. A scheme proposal is accepted with its
   * concepts and answers `scheme_accepted` in place of `change_accepted`;
   * unlike the RPC, the route also accepts an add or a subject proposal (the
   * result then has neither).
   *
   * For an admin or a tenant operator only. A refusal throws with the
   * server's code: `not_a_proposal` (404), `not_pending`, `plan_required` /
   * `plan_stale` (409; the error's `bodyText` carries `fingerprint`, the
   * ontology's current one), `partially_applied` (409; `bodyText` carries
   * `applied`), `entry_locked`, `rename_job_pending`, `target_changed`,
   * `invalid_proposal` (422), `ontology_unavailable` (503).
   *
   * With `runQuestions` the competency questions run immediately before the
   * accept writes and again once it applied, and the result carries
   * `questions_run` ({@link OntologyQuestionsCompare}). A refused accept
   * answers no run; nothing is stored.
   *
   * A generated scheme drawn from a draft starts a placements job (RFC HU
   * P6), whose id `scheme_accepted.job` carries; `margins` sets its threshold
   * per level, keyed by the level (`{"2": 0.05}`; a negative or null margin
   * turns a level off), node_stats assign's defaults when absent.
   */
  async acceptOntologyChange(
    chunkId: string,
    opts?: {
      tenant?: string;
      planFingerprint?: string;
      runQuestions?: boolean;
      margins?: Record<string, number | null>;
      signal?: AbortSignal;
    },
  ): Promise<AcceptOntologyChangeResult> {
    const q = opts?.tenant !== undefined
      ? `?tenant=${encodeURIComponent(opts.tenant)}`
      : "";
    const body: Record<string, unknown> = { chunk_id: chunkId, action: "accept" };
    if (opts?.planFingerprint) body.plan_fingerprint = opts.planFingerprint;
    if (opts?.runQuestions) body.run_questions = true;
    if (opts?.margins) body.margins = opts.margins;
    return postJSON<AcceptOntologyChangeResult>(
      this.ctx,
      `/v1/_ontology/proposals${q}`,
      body,
      opts,
    );
  }

  /**
   * Roll the tenant ontology back to release `seq`: apply the plan of
   * `{op: "release", seq}` ({@link planOntology}), which the server computes
   * again and refuses unless `planFingerprint` is still its fingerprint. The
   * writes go through the ontology's own guards; a write by anyone else stops
   * the rollback. Never automatic. Mirrors POST /v1/_ontology/rollback.
   *
   * For an admin or a tenant operator only. A refusal throws with the server's
   * code: `plan_required` / `plan_stale` (409; the error's `bodyText` carries
   * `fingerprint`, the ontology's current one), `partially_applied` (409;
   * `bodyText` carries `applied`), `rename_job_pending`, `entry_locked`,
   * `invalid_request`, `invalid_body`, `entry_not_found`, `forbidden`,
   * `unavailable`.
   *
   * With `runQuestions` the competency questions run immediately before the
   * rollback writes and again once it applied, and the result carries
   * `questions_run` ({@link OntologyQuestionsCompare}). A refused rollback
   * answers no run; nothing is stored.
   */
  async rollbackOntology(
    seq: number,
    planFingerprint: string,
    opts?: { tenant?: string; runQuestions?: boolean; signal?: AbortSignal },
  ): Promise<ApplyOntologyRollbackResult> {
    const q = opts?.tenant !== undefined
      ? `?tenant=${encodeURIComponent(opts.tenant)}`
      : "";
    const body: Record<string, unknown> = { seq, plan_fingerprint: planFingerprint };
    if (opts?.runQuestions) body.run_questions = true;
    return postJSON<ApplyOntologyRollbackResult>(
      this.ctx,
      `/v1/_ontology/rollback${q}`,
      body,
      opts,
    );
  }

  /**
   * Move a scheme's concepts into a scheme document (`to: "document"`) or
   * back into the ontology document (`to: "inline"`), in place: every concept
   * keeps its chunk id (RFC GM P1.5 PR7). `scheme` is the scheme entry's chunk
   * id or its name; `documentId`, for `"document"` only, an existing empty
   * tenant document (omitted, the move creates one). The server plans
   * `{op: "move_scheme", entry, parent?}` again ({@link planOntology}) and
   * refuses unless `planFingerprint` is still that plan's. Never automatic.
   * Mirrors POST /v1/_ontology/schemes/move, and the gRPC MoveOntologyScheme
   * RPC.
   *
   * For an admin or a tenant operator only; `tenant` is honored only for an
   * admin token, and the fingerprint must come from a plan of that tenant. A
   * refusal wrote nothing and throws with the server's code: `plan_required` /
   * `plan_stale` (409; the error's `bodyText` parses as
   * {@link OntologySchemeMovePlanRefusal}: the current `fingerprint`, to send
   * back, and the current `plan`), `scheme_move_refused` (409; the message
   * says why), `invalid_request` (422), `invalid_body`, `entry_not_found`,
   * `forbidden`, `unavailable`.
   */
  async moveOntologyScheme(
    scheme: string,
    to: "document" | "inline",
    opts?: { documentId?: string; planFingerprint?: string; tenant?: string; signal?: AbortSignal },
  ): Promise<MoveOntologySchemeResult> {
    const q = opts?.tenant !== undefined
      ? `?tenant=${encodeURIComponent(opts.tenant)}`
      : "";
    const body: Record<string, unknown> = { scheme, to };
    if (opts?.documentId) body.document_id = opts.documentId;
    if (opts?.planFingerprint) body.fingerprint = opts.planFingerprint;
    return postJSON<MoveOntologySchemeResult>(
      this.ctx,
      `/v1/_ontology/schemes/move${q}`,
      body,
      opts,
    );
  }

  /**
   * Give an empty scheme of the tenant ontology a scheme document (RFC GM
   * P1.5): an empty tenant document is created and `@document <id>` written
   * into the scheme's entry through the ontology's own guards (the plan gate,
   * `@locked`, the peer-binding refusal); a refused write deletes the document
   * again. `scheme` is the name of an in-force scheme with no concepts and no
   * chunk under its entry ({@link moveOntologyScheme} moves one that has
   * them). `title` defaults to `"<scheme> concepts"`, `path` to the ontology
   * document's Path name plus `-schemes/<scheme>`; `planFingerprint` is a
   * plan's fingerprint, for a scheme something rests on. Mirrors POST
   * /v1/_ontology/schemes/document, and the gRPC CreateOntologySchemeDocument
   * RPC.
   *
   * For an admin or a tenant operator only; `tenant` is honored only for an
   * admin token. A refusal left no document and throws with the server's
   * code: `scheme_not_found` (404); `scheme_retired`, `scheme_has_document`,
   * `scheme_not_empty`, `entry_locked`, `entry_write_refused` (409);
   * `plan_required` / `plan_stale` (409; the error's `bodyText` parses as
   * {@link OntologySchemeDocumentPlanRefusal}, its `fingerprint` the current
   * one to send back); `invalid_body` (400), `forbidden` (403),
   * `document_refused` (422, the title or path), `ontology_unavailable` (503).
   */
  async createOntologySchemeDocument(
    scheme: string,
    opts?: { title?: string; path?: string; planFingerprint?: string; tenant?: string; signal?: AbortSignal },
  ): Promise<CreateOntologySchemeDocumentResult> {
    const q = opts?.tenant !== undefined
      ? `?tenant=${encodeURIComponent(opts.tenant)}`
      : "";
    const body: Record<string, unknown> = { scheme };
    if (opts?.title) body.title = opts.title;
    if (opts?.path) body.path = opts.path;
    if (opts?.planFingerprint) body.fingerprint = opts.planFingerprint;
    return postJSON<CreateOntologySchemeDocumentResult>(
      this.ctx,
      `/v1/_ontology/schemes/document${q}`,
      body,
      opts,
    );
  }

  /**
   * List one level of a scheme of the tenant ontology as a document tree
   * (RFC HU P1): the node's narrower concepts with their member counts, and
   * the documents placed on the node itself. `node` is a concept's chunk id or
   * tag, or `"(unplaced)"` for the documents of the classes the scheme
   * arranges placed under none of its concepts; omitted, the scheme's top. A
   * document is placed by a `subject` statement to a concept;
   * `includeProposed` counts and lists proposed placements too. Only the
   * documents the caller may read are listed or counted. `next_cursor` pages
   * the documents only (pass it back as `after`); `limit` is 1..500, the
   * default 100. Writes nothing. Mirrors GET /v1/_ontology/schemes/tree, and
   * the gRPC OntologySchemeTree RPC.
   *
   * Open to members as to operators; `tenant` is honored only for an admin
   * token. A refusal throws with the server's code: `invalid_scheme`,
   * `invalid_limit`, `invalid_include_proposed` (400), `forbidden` (403),
   * `scheme_not_found`, `node_not_found` (404), `ontology_unavailable` (503).
   */
  async ontologySchemeTree(
    scheme: string,
    opts?: {
      node?: string;
      after?: string;
      limit?: number;
      includeProposed?: boolean;
      tenant?: string;
      signal?: AbortSignal;
    },
  ): Promise<OntologySchemeTreeResult> {
    const q = new URLSearchParams({ scheme });
    if (opts?.node) q.set("node", opts.node);
    if (opts?.after) q.set("after", opts.after);
    if (opts?.limit !== undefined) q.set("limit", String(opts.limit));
    if (opts?.includeProposed) q.set("include_proposed", "true");
    if (opts?.tenant !== undefined) q.set("tenant", opts.tenant);
    return jsonFetch<OntologySchemeTreeResult>(
      this.ctx,
      `/v1/_ontology/schemes/tree?${q.toString()}`,
      opts,
    );
  }

  /**
   * Add, remove and move documents' placements under the concepts of one
   * scheme of the tenant ontology, in bulk (RFC HU P3). `changes` holds 1 to
   * 500 changes, each `{document_id, add?, remove?}` with a concept's chunk id
   * or tag; both `add` and `remove` is a move. A placement is a `subject`
   * statement from the document's root to the concept: an add asserts one
   * (method manual) or accepts the document's proposed one; a remove expires
   * a live one (reason `removed`) or rejects a proposed one. Each change is
   * made or refused on its own, its `outcome` in `results`; `dryRun` answers
   * the same outcomes and writes nothing. Never a title. Mirrors POST
   * /v1/_ontology/placements, and the gRPC OntologyPlacements RPC.
   *
   * For an admin or a tenant operator only; `tenant` is honored only for an
   * admin token. A refused call throws with the server's code:
   * `invalid_body`, `invalid_request` (400), `forbidden` (403),
   * `scheme_not_found` (404), `ontology_unavailable` (503).
   */
  async ontologyPlacements(
    scheme: string,
    changes: OntologyPlacementChange[],
    opts?: { dryRun?: boolean; tenant?: string; signal?: AbortSignal },
  ): Promise<OntologyPlacementsResult> {
    const q = opts?.tenant !== undefined
      ? `?tenant=${encodeURIComponent(opts.tenant)}`
      : "";
    const body: Record<string, unknown> = { scheme, changes };
    if (opts?.dryRun) body.dry_run = true;
    return postJSON<OntologyPlacementsResult>(
      this.ctx,
      `/v1/_ontology/placements${q}`,
      body,
      opts,
    );
  }

  /**
   * List the tenant ontology's releases — the copies taken when it was
   * confirmed and on each applied or rolled-back change, the newest 50 kept —
   * newest first. Writes nothing. Mirrors GET /v1/_ontology/releases.
   *
   * For an admin or a tenant operator only: a release keeps the ontology's
   * text after an edit or an erasure removed it. `tenant` is honored only for
   * an admin token. A refusal throws with the server's code: `forbidden`,
   * `unavailable`.
   */
  async listOntologyReleases(
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<ListOntologyReleasesResult> {
    const q = opts?.tenant !== undefined
      ? `?tenant=${encodeURIComponent(opts.tenant)}`
      : "";
    return jsonFetch<ListOntologyReleasesResult>(
      this.ctx,
      `/v1/_ontology/releases${q}`,
      opts,
    );
  }

  /**
   * Read one release of the tenant ontology by its sequence number: its
   * header, the plan summary of the change it applied (an `apply` release)
   * and the ontology it copied, rendered as Markdown (`export_md`). Mirrors
   * GET /v1/_ontology/releases/{seq}.
   *
   * Operator only, as {@link listOntologyReleases}. A refusal throws with the
   * server's code: `invalid_request` (not a positive integer), `forbidden`,
   * `release_not_found`, `unavailable`.
   */
  async getOntologyRelease(
    seq: number,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<GetOntologyReleaseResult> {
    const q = opts?.tenant !== undefined
      ? `?tenant=${encodeURIComponent(opts.tenant)}`
      : "";
    return jsonFetch<GetOntologyReleaseResult>(
      this.ctx,
      `/v1/_ontology/releases/${encodeURIComponent(String(seq))}${q}`,
      opts,
    );
  }

  /**
   * Compare two releases of the tenant ontology, or a release with the
   * ontology in force, entry by entry: what was added, removed, renamed,
   * moved, retired, or had its meaning or directives changed. Writes nothing.
   * Mirrors GET /v1/_ontology/releases/diff.
   *
   * `from` is a release's sequence number; `to` another's, or `"current"`
   * (the default) for the ontology as it stands now. A rename is one changed
   * entry, never an add and a remove.
   *
   * Operator only, as {@link listOntologyReleases}. A refusal throws with the
   * server's code: `invalid_request`, `forbidden`, `release_not_found`,
   * `unavailable`.
   */
  async diffOntologyReleases(
    from: number,
    to: number | "current" = "current",
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<DiffOntologyReleasesResult> {
    const q = new URLSearchParams({ from: String(from), to: String(to) });
    if (opts?.tenant !== undefined) q.set("tenant", opts.tenant);
    return jsonFetch<DiffOntologyReleasesResult>(
      this.ctx,
      `/v1/_ontology/releases/diff?${q.toString()}`,
      opts,
    );
  }

  /**
   * Read the tenant's ontology job — the class rename or concept re-tag
   * carrying a change through the stored rows of the tenant scope and every
   * user and agent scope: the unfinished one, else the one updated last;
   * `job` is `null` when the tenant never had one. Writes nothing. Mirrors
   * GET /v1/_ontology/job.
   *
   * For an admin or a tenant operator only. `tenant` is honored only for an
   * admin token. A refusal throws with the server's code: `forbidden`,
   * `unavailable`.
   */
  async getOntologyJob(
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<OntologyJobResult> {
    const q = opts?.tenant !== undefined
      ? `?tenant=${encodeURIComponent(opts.tenant)}`
      : "";
    return jsonFetch<OntologyJobResult>(this.ctx, `/v1/_ontology/job${q}`, opts);
  }

  /**
   * Read one page of a concept scheme of the tenant ontology (RFC GM P1.5).
   * The ontology's read cuts a scheme over 500 concepts and carries
   * `concepts_total` and `concepts_next` on it; pass `concepts_next` (then
   * each page's `next`) as `after` to read on. `limit` is 1 to 500 (the
   * default). Writes nothing. Mirrors GET /v1/_ontology/schemes/concepts.
   *
   * A draft's schemes are paged too. `tenant` is honored only for an admin
   * token. A refusal throws with the server's code: `invalid_limit` (400),
   * `scheme_not_found` (404), `cursor_stale` (409: `after` no longer names a
   * concept of the scheme — page again from the start), and
   * `ontology_unavailable` (503). When two pages' `content_version` differ
   * (both present), the scheme changed between them: page again from the
   * start.
   */
  async getOntologySchemeConcepts(
    scheme: string,
    opts?: { after?: string; limit?: number; tenant?: string; signal?: AbortSignal },
  ): Promise<OntologySchemeConceptsPage> {
    const q = new URLSearchParams({ scheme });
    if (opts?.after) q.set("after", opts.after);
    if (opts?.limit !== undefined) q.set("limit", String(opts.limit));
    if (opts?.tenant !== undefined) q.set("tenant", opts.tenant);
    return jsonFetch<OntologySchemeConceptsPage>(
      this.ctx,
      `/v1/_ontology/schemes/concepts?${q.toString()}`,
      opts,
    );
  }

  /**
   * Give the tenant's unfinished ontology job one slice of work (about 20
   * seconds) under the ontology rename lease, from the scope and step it is
   * at, as the next class rename or concept move would; a job whose change
   * never reached the ontology is marked `abandoned`. Resolves to the job as
   * the slice left it; call again while it is unfinished. Mirrors POST
   * /v1/_ontology/job/resume.
   *
   * `id` (from {@link getOntologyJob}) is required: the resume is refused
   * unless that job is still the unfinished one, so a resume aimed at a job
   * that has since finished cannot carry on a newer one. Operator only, as
   * {@link getOntologyJob}. A refusal throws with the server's code:
   * `job_not_found`, `job_busy`, `invalid_body` (also an empty `id`),
   * `forbidden`, `unavailable`.
   */
  async resumeOntologyJob(
    opts: { id: string; tenant?: string; signal?: AbortSignal },
  ): Promise<OntologyJobResult> {
    const q = opts.tenant !== undefined
      ? `?tenant=${encodeURIComponent(opts.tenant)}`
      : "";
    return postJSON<OntologyJobResult>(
      this.ctx,
      `/v1/_ontology/job/resume${q}`,
      { id: opts.id },
      opts,
    );
  }

  /**
   * Refit one lens's 3D map of the tenant's documents now and place the
   * documents on it, rather than waiting for the projection sweeper (RFC HU
   * P6). Mirrors POST /v1/_ontology/lenses/refit. `lens` is a lens of the
   * ontology's Lenses section in force, or the built-in `raw`. With the 3D
   * map off, no embedder or no vector store, it resolves to `status:
   * "skipped"` with a `note`. Operator only. A refusal throws with the
   * server's code: `lens_unavailable` (no lens of the name in force, or a
   * subspace lens with no basis yet), `invalid_body` (also an empty `lens`),
   * `forbidden`, `unavailable`.
   */
  async refitLensMap(
    opts: { lens: string; tenant?: string; signal?: AbortSignal },
  ): Promise<RefitLensMapResult> {
    const q = opts.tenant !== undefined
      ? `?tenant=${encodeURIComponent(opts.tenant)}`
      : "";
    return postJSON<RefitLensMapResult>(
      this.ctx,
      `/v1/_ontology/lenses/refit${q}`,
      { lens: opts.lens },
      opts,
    );
  }

  /**
   * The statement review queue: a scope's proposed relations (or another
   * `filter.status`), narrowed by `filter`, newest first, or with
   * `summarize: true` their counts by kind, method, from-path prefix and
   * judge verdict. Rows the caller may not read are left out. Mirrors
   * GET /v1/_statements/review. `scope` is `tenant` (default) or `user`;
   * `tenant` is honored only for an admin token. With `scope: "user"`,
   * `scopeId` names whose user documents: an admin or a tenant operator may
   * name another subject of its tenant, a member only itself. Each summary
   * group carries `filter`, which selects exactly that group.
   */
  async listReviewQueue(opts?: {
    filter?: ReviewQueueFilter;
    summarize?: boolean;
    limit?: number;
    after?: string;
    order?: "created" | "verified";
    scope?: "tenant" | "user";
    scopeId?: string;
    tenant?: string;
    signal?: AbortSignal;
  }): Promise<ReviewQueueResult> {
    const params = new URLSearchParams();
    for (const [k, v] of Object.entries(opts?.filter ?? {})) {
      if (v === undefined) continue;
      if (Array.isArray(v)) params.set(k, v.join(","));
      else params.set(k, String(v));
    }
    if (opts?.summarize) params.set("summarize", "true");
    if (opts?.limit !== undefined) params.set("limit", String(opts.limit));
    if (opts?.after) params.set("after", opts.after);
    if (opts?.order) params.set("order", opts.order);
    if (opts?.scope) params.set("scope", opts.scope);
    if (opts?.scopeId) params.set("scope_id", opts.scopeId);
    if (opts?.tenant !== undefined) params.set("tenant", opts.tenant);
    const q = params.toString() ? `?${params.toString()}` : "";
    return jsonFetch<ReviewQueueResult>(this.ctx, `/v1/_statements/review${q}`, opts);
  }

  /**
   * Accept or reject proposed statements in bulk, named by `ids` or by the
   * queue's `filter`, at most 1000 per call (`max`). A DRY RUN unless
   * `dryRun: false`: it returns `matched`, a sample of 20 and the kind/method
   * breakdown. To rule, call again with `dryRun: false` and `expectCount` set
   * to the dry run's `matched`; a queue that changed in between is refused
   * (`queue_changed`) and nothing is ruled. `reason` is required to reject.
   * Each statement is ruled as `accept_statement` / `reject_statement` would,
   * with a result per statement, and records `ruled_by: bulk:<ruling_id>`.
   * Mirrors POST /v1/_statements/rule.
   *
   * `demote` takes live asserted statements back to proposed instead (the
   * filter's `status` is `asserted`), with the same dry run; `reason` is
   * required and recorded on each. It leaves a statement a person wrote or
   * an operator ruled on (`statement_manual`, `statement_operator_ruled`),
   * is an admin's or a tenant operator's alone, and is not reverted: accept
   * its statements again.
   *
   * For an admin or a tenant operator (write on each from-document), or a
   * member holding the access-control action `review` on the from-document's
   * path; what the caller may not rule on is skipped and counted. A refusal
   * throws with the server's code: `invalid_request`, `forbidden`,
   * `queue_changed`, `unavailable`.
   */
  async ruleStatements(
    action: "accept" | "reject" | "demote",
    select: { ids: string[] } | { filter: ReviewQueueFilter },
    opts?: {
      reason?: string;
      dryRun?: boolean;
      expectCount?: number;
      max?: number;
      scope?: "tenant" | "user";
      scopeId?: string;
      tenant?: string;
      signal?: AbortSignal;
    },
  ): Promise<RuleStatementsResult> {
    const body: Record<string, unknown> = { action, ...select };
    if (opts?.reason !== undefined) body.reason = opts.reason;
    if (opts?.dryRun !== undefined) body.dry_run = opts.dryRun;
    if (opts?.expectCount !== undefined) body.expect_count = opts.expectCount;
    if (opts?.max !== undefined) body.max = opts.max;
    if (opts?.scope !== undefined) body.scope = opts.scope;
    if (opts?.scopeId !== undefined) body.scope_id = opts.scopeId;
    if (opts?.tenant !== undefined) body.tenant = opts.tenant;
    return postJSON<RuleStatementsResult>(this.ctx, "/v1/_statements/rule", body, opts);
  }

  /**
   * Undo a bulk ruling: each statement it ruled goes back to its status
   * before, if nothing changed it since (no new evidence, no maintenance, no
   * later ruling); a rejected one is no longer refused when proposed again.
   * Changed ones are listed and left. Same authority as
   * {@link ruleStatements}. Mirrors POST /v1/_statements/revert; an unknown
   * ruling throws `ruling_not_found`.
   */
  async revertRuling(
    rulingId: string,
    opts?: { scope?: "tenant" | "user"; scopeId?: string; tenant?: string; signal?: AbortSignal },
  ): Promise<RevertRulingResult> {
    const body: Record<string, unknown> = { ruling_id: rulingId };
    if (opts?.scope !== undefined) body.scope = opts.scope;
    if (opts?.scopeId !== undefined) body.scope_id = opts.scopeId;
    if (opts?.tenant !== undefined) body.tenant = opts.tenant;
    return postJSON<RevertRulingResult>(this.ctx, "/v1/_statements/revert", body, opts);
  }

  /**
   * The scope's bulk rulings and their reverts, newest first (`limit`
   * default 20, at most 100; `after` = the previous page's `next_cursor`),
   * so an undo can be found after the ruling's own answer is gone. An
   * operator sees every ruling, a member only its own; each names what it
   * selected as the filter or a count of ids, never the ids. Mirrors
   * GET /v1/_statements/rulings.
   */
  async listRulings(opts?: {
    limit?: number;
    after?: string;
    scope?: "tenant" | "user";
    scopeId?: string;
    tenant?: string;
    signal?: AbortSignal;
  }): Promise<ListRulingsResult> {
    const params = new URLSearchParams();
    if (opts?.limit !== undefined) params.set("limit", String(opts.limit));
    if (opts?.after) params.set("after", opts.after);
    if (opts?.scope) params.set("scope", opts.scope);
    if (opts?.scopeId) params.set("scope_id", opts.scopeId);
    if (opts?.tenant !== undefined) params.set("tenant", opts.tenant);
    const q = params.toString() ? `?${params.toString()}` : "";
    return jsonFetch<ListRulingsResult>(this.ctx, `/v1/_statements/rulings${q}`, opts);
  }

  /**
   * Run the tenant's review policy (the ontology's Review section, or the
   * policy `@auto_assert` implies) over the proposals already in the queue,
   * narrowed by `filter` (its status, if any, must be `proposed`). A DRY RUN
   * unless `dryRun: false`: it returns `matched`, what the policy would
   * accept, reject, route to the judge or leave for a person, the count per
   * rule and a sample. To apply, call again with `dryRun: false` and
   * `expectCount` set to the dry run's `matched`: at most `max` (default and
   * ceiling 1000) accepts and rejects are ruled as one ruling —
   * {@link revertRuling} undoes it — each statement recording
   * `ruled_by: policy:<rule>@<ontology version>`; the rest are `deferred`.
   * Mirrors POST /v1/_statements/apply_policy.
   *
   * For an admin or a tenant operator only: a member is refused
   * (`forbidden`) even holding `review`. A refusal throws with the server's
   * code: `invalid_request` (no policy in force, or the Review section has
   * issues), `forbidden`, `queue_changed`, `unavailable`.
   */
  async applyReviewPolicy(opts?: {
    filter?: ReviewQueueFilter;
    dryRun?: boolean;
    expectCount?: number;
    max?: number;
    scope?: "tenant" | "user";
    scopeId?: string;
    tenant?: string;
    signal?: AbortSignal;
  }): Promise<ApplyReviewPolicyResult> {
    const body: Record<string, unknown> = {};
    if (opts?.filter !== undefined) body.filter = opts.filter;
    if (opts?.dryRun !== undefined) body.dry_run = opts.dryRun;
    if (opts?.expectCount !== undefined) body.expect_count = opts.expectCount;
    if (opts?.max !== undefined) body.max = opts.max;
    if (opts?.scope !== undefined) body.scope = opts.scope;
    if (opts?.scopeId !== undefined) body.scope_id = opts.scopeId;
    if (opts?.tenant !== undefined) body.tenant = opts.tenant;
    return postJSON<ApplyReviewPolicyResult>(this.ctx, "/v1/_statements/apply_policy", body, opts);
  }

  async compactRun(
    runId: string,
    opts?: { reason?: string; signal?: AbortSignal },
  ): Promise<CompactRunResult> {
    const body: Record<string, unknown> = {};
    if (opts?.reason !== undefined) body.reason = opts.reason;
    return postJSON<CompactRunResult>(
      this.ctx,
      `/v1/runs/${encodeURIComponent(runId)}/compact`,
      body,
      opts,
    );
  }

  /** Permanently delete a run and every run it spawned, with what is stored
   *  about them: transcripts, their sessions when no other run is left in
   *  them, interrupts, evaluations of them, queued memory rows and indexed
   *  turns. The usage ledger (tokens, cost) is kept. Mirrors
   *  `DELETE /v1/runs/{run_id}/tree`.
   *
   *  Needs the `runs:delete` scope (an admin and a tenant operator have it;
   *  any other token only if it was granted at mint) — a token without it
   *  raises `LoomcycleError` with status 403. A run that does not exist, was
   *  already deleted, or is not yours to read resolves with `deleted_runs: 0`
   *  rather than raising, so repeating the call is safe. A tree holding a run
   *  that is still running, awaiting input or paused deletes nothing and
   *  raises `LoomcycleError` with `code: "run_tree_live"` (status 409): cancel
   *  it first. `not_reached` names where a copy may remain that this call
   *  cannot remove. To discard a configured run that never started, use
   *  {@link LoomcycleClient.deleteConfiguredRun}. */
  async deleteRunTree(runId: string, opts?: { signal?: AbortSignal }): Promise<RunTreeDeletion> {
    return deleteJSON<RunTreeDeletion>(this.ctx, `/v1/runs/${encodeURIComponent(runId)}/tree`, opts);
  }

  /** Permanently delete every run of a session, each with the runs it
   *  spawned — {@link LoomcycleClient.deleteRunTree} for all of them at once.
   *  `cascade: "children"` is required and is the only mode: there is no
   *  delete that leaves sub-agent runs behind. Mirrors
   *  `DELETE /v1/sessions/{session_id}?cascade=children`. Same scope, same
   *  zero-count answer for a session you cannot read, same `run_tree_live`
   *  refusal. */
  async deleteSession(
    sessionId: string,
    opts: { cascade: "children"; signal?: AbortSignal },
  ): Promise<RunTreeDeletion> {
    return deleteJSON<RunTreeDeletion>(
      this.ctx,
      `/v1/sessions/${encodeURIComponent(sessionId)}?cascade=${encodeURIComponent(opts.cascade)}`,
      opts,
    );
  }

  /**
   * Replay a session's transcript into a NEW session bound to a (possibly
   * different) target agent, so that agent continues from the same context
   * (RFC BJ Phase 4). `sourceSessionId` is the source; the returned
   * `new_session_id` is a fresh session you continue with the normal message
   * path — the carried context replays automatically. Pass `compress` to
   * collapse the carried history to a summary + recent tail.
   */
  async replaySession(
    sourceSessionId: string,
    opts: { agent: string; compress?: boolean; signal?: AbortSignal },
  ): Promise<ReplaySessionResult> {
    const body: Record<string, unknown> = { agent: opts.agent };
    if (opts.compress !== undefined) body.compress = opts.compress;
    return postJSON<ReplaySessionResult>(
      this.ctx,
      `/v1/sessions/${encodeURIComponent(sourceSessionId)}/replay`,
      body,
      opts,
    );
  }

  /**
   * Stop the CURRENT turn of a live interactive run (its in-flight generation +
   * the tool calls it started) and park it at awaiting_input — session +
   * transcript intact, ready for the next message. This is the "Esc" gesture,
   * NOT whole-run cancel ({@link LoomcycleClient.cancelAgent}), which terminates
   * the run. Returns `{ run_id, stopped, parked }`.
   *
   * A team walk's run (the `run_id` a detached `runTeam` returns) has no turns,
   * so this ENDS the walk and the runs it spawned: `{ stopped: true, parked:
   * false }`, recorded as cancelled. Walks are reachable on the replica running
   * them only.
   *
   * Rejects with RunBusyError (409) when the run isn't mid-turn or isn't
   * interactive (also before its first turn has begun: that turn then runs),
   * with a 409 of code `run_queued` (`retryable`) while the run has not
   * started, and with AgentNotFoundError (404) for an unknown / cross-tenant
   * run.
   * Mirrors POST /v1/runs/{run_id}/cancel. (RFC BH)
   */
  async cancelTurn(
    runId: string,
    opts?: { reason?: string; signal?: AbortSignal },
  ): Promise<CancelTurnResult> {
    const body: Record<string, unknown> = {};
    if (opts?.reason !== undefined) body.reason = opts.reason;
    return postJSON<CancelTurnResult>(
      this.ctx,
      `/v1/runs/${encodeURIComponent(runId)}/cancel`,
      body,
      opts,
    );
  }

  /**
   * Deliver a verdict on a run held for review (one started or retuned with
   * `review: true`, whose stream has emitted `awaiting_review`).
   *
   * - `approve` — the run completes on the answer it was held on.
   * - `reject` with `feedback` — the feedback becomes the run's next user turn;
   *   it revises and is held again.
   * - `reject` without feedback — the run ends with status `rejected`.
   *
   * Rejects with a LoomcycleError of status 409 (body code `not_held`) when
   * the run is live but not held, NotFoundError (404) for an unknown, finished
   * or cross-tenant run, and InvalidArgumentError (400) for feedback on an
   * approval.
   *
   * `opts.round` is the round of the answer you read (`held_review.round` on
   * {@link getRun}, or the `awaiting_review` event). When the run is held at
   * another round, because someone else sent the answer back meanwhile, the
   * verdict is refused with 409 (body code `round_mismatch`, `round` the current
   * one) instead of ruling on a revision you have not seen. Omit it to rule on
   * whatever is held. Mirrors POST /v1/runs/{run_id}/review.
   */
  async reviewRun(
    runId: string,
    decision: "approve" | "reject",
    opts?: { feedback?: string; round?: number; signal?: AbortSignal },
  ): Promise<ReviewRunResult> {
    const body: Record<string, unknown> = { decision };
    if (opts?.feedback !== undefined) body.feedback = opts.feedback;
    if (opts?.round !== undefined) body.round = opts.round;
    return postJSON<ReviewRunResult>(
      this.ctx,
      `/v1/runs/${encodeURIComponent(runId)}/review`,
      body,
      opts,
    );
  }

  // ---- Agent metadata ----

  /** Read one agent's status + usage stats. Raises AgentNotFoundError
   *  when the agent_id is unknown. */
  async getAgent(agentId: string, opts?: { signal?: AbortSignal }): Promise<Agent> {
    return jsonFetch<Agent>(this.ctx, `/v1/agents/${encodeURIComponent(agentId)}`, opts);
  }

  /** Read one run by its run id — the same {@link Agent} shape as
   *  {@link getAgent}. An agent id can name many runs (every walk of a team
   *  is filed under `team:<name>`, which getAgent cannot address) and
   *  getAgent answers the latest; a run id names one. Raises NotFoundError
   *  for an unknown run, or one the caller may not see. */
  async getRun(runId: string, opts?: { signal?: AbortSignal }): Promise<Agent> {
    return jsonFetch<Agent>(this.ctx, `/v1/runs/${encodeURIComponent(runId)}`, opts);
  }

  /** Cancel a live agent (cascades to children via parent_agent_id).
   *  Returns count of agents cancelled. Idempotent — already-terminated
   *  agents return 0. */
  async cancelAgent(
    agentId: string,
    opts?: { reason?: string; signal?: AbortSignal },
  ): Promise<CancelAgentResult> {
    const resp = await postJSON<{ cancelled_count: number }>(
      this.ctx,
      `/v1/agents/${encodeURIComponent(agentId)}/cancel`,
      { reason: opts?.reason ?? "" },
      opts,
    );
    return { cancelledCount: resp.cancelled_count };
  }

  /** List a user's recent agent runs (at most 100), optionally filtered by
   *  status. With no `status` only running runs are returned; `"all"` returns
   *  every status; several statuses list a run in any of them.
   *
   *  `awaitedState` lists only running runs blocked on one of the named waits
   *  (`"review"`, `"input"`, …). The state is derived per run, so the server
   *  reads at most 1,000 running runs; the returned array carries
   *  `truncated: true` when it stopped with some unread.
   *
   *  v0.9.x — `parentAgentId` narrows the result CLIENT-SIDE to runs
   *  whose `parent_agent_id` matches. The server still returns the
   *  full set (server-side `?parent_agent_id=` filter is a future
   *  request); the adapter trims before returning. Useful for the
   *  n8n trigger pattern "show me all sub-runs spawned by parent X." */
  async listUserAgents(userId: string, opts?: ListUserAgentsOptions): Promise<AgentList> {
    const params = new URLSearchParams();
    for (const s of ([] as string[]).concat(opts?.status ?? [])) params.append("status", s);
    for (const s of ([] as string[]).concat(opts?.awaitedState ?? [])) params.append("awaited_state", s);
    if (opts?.tenant) params.set("tenant", opts.tenant);
    const q = params.toString() ? `?${params.toString()}` : "";
    const resp = await jsonFetch<ListAgentsResponse>(
      this.ctx,
      `/v1/users/${encodeURIComponent(userId)}/agents${q}`,
      opts,
    );
    let out: AgentList = resp.agents ?? [];
    if (opts?.parentAgentId !== undefined && opts.parentAgentId !== "") {
      out = out.filter((a) => a.parent_agent_id === opts.parentAgentId);
    }
    if (resp.truncated) out.truncated = true;
    return out;
  }

  /** One page of a team walk's runs — the walk's own run (its run id IS the
   *  walk id) and every member it spawned, oldest first. The walk's own row
   *  carries its `result` (with the `terminal` it reached); member rows do
   *  not. Pass the page's `next_cursor` back as `cursor` for the next one; it
   *  is "" on the last. `limit` defaults to 100, at most 1000. Mirrors
   *  `GET /v1/runs?walk_id=`. Raises NotFoundError for an unknown walk, or
   *  one the caller may not see. */
  async listWalkRuns(
    walkId: string,
    opts?: { limit?: number; cursor?: string; signal?: AbortSignal },
  ): Promise<WalkRunsPage> {
    const params = new URLSearchParams({ walk_id: walkId });
    if (opts?.limit !== undefined) params.set("limit", String(opts.limit));
    if (opts?.cursor) params.set("cursor", opts.cursor);
    const resp = await jsonFetch<WalkRunsPage>(this.ctx, `/v1/runs?${params.toString()}`, opts);
    return { agents: resp.agents ?? [], next_cursor: resp.next_cursor ?? "" };
  }

  /** One page of a run's direct children — the runs it started itself, for
   *  example through the Agent tool — of every status, oldest first. Not the
   *  run itself, and not its grandchildren: call it again on a child for
   *  those. Rows are {@link LoomcycleClient.listWalkRuns}' rows, and none
   *  carries a `result`. Pass the page's `next_cursor` back as `cursor` for
   *  the next one; it is "" on the last. `limit` defaults to 100, at most
   *  1000. Mirrors `GET /v1/runs?parent_run_id=`. Raises NotFoundError for an
   *  unknown run, or one the caller may not see. */
  async listChildRuns(
    parentRunId: string,
    opts?: { limit?: number; cursor?: string; signal?: AbortSignal },
  ): Promise<WalkRunsPage> {
    const params = new URLSearchParams({ parent_run_id: parentRunId });
    if (opts?.limit !== undefined) params.set("limit", String(opts.limit));
    if (opts?.cursor) params.set("cursor", opts.cursor);
    const resp = await jsonFetch<WalkRunsPage>(this.ctx, `/v1/runs?${params.toString()}`, opts);
    return { agents: resp.agents ?? [], next_cursor: resp.next_cursor ?? "" };
  }

  /** One page of team walks, newest first: find a project's walks by the
   *  `labels` they were started with, by the board chunk they were started
   *  on (`boardChunkId`), by team or by status. Each row is a
   *  walk's own run with its `team`, `parent_context.labels`, `team_progress`,
   *  `awaited_state` and `terminal`; read the run for its final text. You get
   *  the walks you may read: a tenant operator every walk of its tenant, anyone
   *  else the walks they started. Pass `next_cursor` back as `cursor`; only ""
   *  is the end. Mirrors `GET /v1/walks`. */
  async listWalks(opts?: ListWalksOptions): Promise<WalksPage> {
    const params = new URLSearchParams();
    for (const [name, value] of Object.entries(opts?.labels ?? {})) params.append("label", `${name}:${value}`);
    if (opts?.boardChunkId) params.set("board_chunk_id", opts.boardChunkId);
    if (opts?.boardScope) params.set("board_scope", opts.boardScope);
    if (opts?.team) params.set("team", opts.team);
    for (const st of opts?.status === undefined ? [] : [opts.status].flat()) params.append("status", st);
    if (opts?.tenant) params.set("tenant", opts.tenant);
    if (opts?.limit !== undefined) params.set("limit", String(opts.limit));
    if (opts?.cursor) params.set("cursor", opts.cursor);
    const qs = params.toString();
    const resp = await jsonFetch<WalksPage>(this.ctx, `/v1/walks${qs ? `?${qs}` : ""}`, opts);
    return { walks: resp.walks ?? [], next_cursor: resp.next_cursor ?? "" };
  }

  /** One page of what happened at each step of a team walk, in the order the
   *  steps ended, while it runs and after: the transition each took, the runs
   *  it started with their answers, and the verdicts on them. `limit` defaults
   *  to 50, at most 200; a page also ends when its texts reach 1 MiB, so go on
   *  until `next_cursor` is "". Throws `NotFoundError` for a walk you cannot
   *  read. Mirrors `GET /v1/walks/{walk_id}/steps`. */
  async listWalkSteps(
    walkId: string,
    opts?: { limit?: number; cursor?: string; signal?: AbortSignal },
  ): Promise<WalkStepsPage> {
    const params = new URLSearchParams();
    if (opts?.limit !== undefined) params.set("limit", String(opts.limit));
    if (opts?.cursor) params.set("cursor", opts.cursor);
    const qs = params.toString();
    return jsonFetch<WalkStepsPage>(this.ctx, `/v1/walks/${encodeURIComponent(walkId)}/steps${qs ? `?${qs}` : ""}`, opts);
  }

  /** Aggregated token-usage + cost report (RFC AV). Group by any of
   *  tenant/user/provider/model/source/purpose/tier/user_tier/agent/class/
   *  function_key over
   *  an optional time window, split into periods with `bucket`;
   *  group by `source` for the operator-vs-tenant split, by `purpose` to see
   *  what OCR and speech-to-text cost (a row's `audio_seconds` is the audio its
   *  speech-to-text calls transcribed). Tenant-scoped server-side: a
   *  tenant principal sees only its own tenant (the `tenant` focus is
   *  admin-only). Mirrors `GET /v1/_usage`. */
  async usageReport(opts?: {
    /** Dimensions to group by (default server-side: tenant,source). */
    groupBy?: UsageDimension[];
    /** RFC3339 window bounds (inclusive); omit for unbounded. */
    from?: string;
    to?: string;
    /** Super-admin tenant focus (?tenant=); ignored for a tenant principal. */
    tenant?: string;
    /** Split the window into UTC periods; each row then carries `period`.
     *  `hour` reaches only `detail_since` onward. */
    bucket?: UsageBucket;
    /** Keep the `top` largest values of the first `groupBy` dimension (by
     *  `topBy`, default cost); the rest fold into rows marked `other`. */
    top?: number;
    topBy?: "cost" | "tokens" | "calls";
    /** Keep rows whose dimension is one of the values. `tenant` is not a
     *  filter: it is the `tenant` focus above. */
    filters?: Partial<Record<Exclude<UsageDimension, "tenant">, string[]>>;
    signal?: AbortSignal;
  }): Promise<UsageReportResponse> {
    const params = new URLSearchParams();
    if (opts?.groupBy && opts.groupBy.length > 0)
      params.set("group_by", opts.groupBy.join(","));
    if (opts?.from) params.set("from", opts.from);
    if (opts?.to) params.set("to", opts.to);
    if (opts?.tenant) params.set("tenant", opts.tenant);
    if (opts?.bucket) params.set("bucket", opts.bucket);
    if (opts?.top) params.set("top", String(opts.top));
    if (opts?.topBy) params.set("top_by", opts.topBy);
    for (const [dim, values] of Object.entries(opts?.filters ?? {})) {
      if (values && values.length > 0) params.set(dim, values.join(","));
    }
    const q = params.toString() ? `?${params.toString()}` : "";
    return jsonFetch<UsageReportResponse>(this.ctx, `/v1/_usage${q}`, opts);
  }

  /** Instance configuration: build identity, the feature matrix, and the live
   *  provider/model/search cascade with coarse active/inactive status. The
   *  out-of-band twin of the in-band `Context op=capabilities`, sharing its
   *  probe server-side so the two cannot disagree. Mirrors `GET /v1/config`.
   *
   *  `view` names the disclosure level the response was rendered at, so you can
   *  tell "this deployment has none" from "you weren't shown them". A deployment
   *  running with `LOOMCYCLE_PUBLIC_CONFIG=1` also serves this **with no
   *  bearer**, returning the narrower `"public"` view — which is what a landing
   *  page fetches directly. `models` is one entry per (provider, model),
   *  deduplicated across plans, with `selected` marking what actually runs. */
  async getConfig(opts?: { signal?: AbortSignal }): Promise<ConfigResponse> {
    return jsonFetch<ConfigResponse>(this.ctx, "/v1/config", opts);
  }

  /** List the per-scope token budgets visible to the caller (RFC AW), each with
   *  its live month-to-date usage. Tenant-scoped server-side: a tenant operator
   *  sees only its own tenant's budgets; an admin sees all (or focuses one via
   *  `tenant`). Mirrors `GET /v1/_limits`. */
  async listLimits(opts?: {
    /** Admin-only tenant focus (?tenant=); ignored for a tenant principal. */
    tenant?: string;
    signal?: AbortSignal;
  }): Promise<TokenLimitsResponse> {
    const q = opts?.tenant ? `?tenant=${encodeURIComponent(opts.tenant)}` : "";
    return jsonFetch<TokenLimitsResponse>(this.ctx, `/v1/_limits${q}`, opts);
  }

  /** Upsert one token budget (RFC AW). A present `soft_limit`/`hard_limit` sets
   *  that tier; omitting it clears the tier (unlimited on that axis) — a
   *  full-row upsert. The operator-global scope + any cross-tenant `tenant_id`
   *  are admin-only (403 otherwise). Mirrors `PUT /v1/_limits`. */
  async setLimit(
    body: SetTokenLimitRequest,
    opts?: { signal?: AbortSignal },
  ): Promise<TokenLimit> {
    return putJSON<TokenLimit>(this.ctx, "/v1/_limits", body, opts);
  }

  /** Delete a token budget → the scope is unlimited again (RFC AW). Same
   *  tenant-confinement as `setLimit`. Mirrors `DELETE /v1/_limits`. */
  async deleteLimit(
    scope: string,
    opts?: {
      /** Required for scope=user (the subject); empty for scope=tenant. */
      scopeId?: string;
      /** Admin-only target tenant; ignored for a tenant principal. */
      tenant?: string;
      signal?: AbortSignal;
    },
  ): Promise<void> {
    const params = new URLSearchParams({ scope });
    if (opts?.scopeId) params.set("scope_id", opts.scopeId);
    if (opts?.tenant) params.set("tenant", opts.tenant);
    return deleteRequest(this.ctx, `/v1/_limits?${params.toString()}`, opts);
  }

  /** The tenant's walk groups: how many team walks of each run at once, and
   *  how many run and wait now. Every member reads them. Mirrors
   *  `GET /v1/_walk_groups`. */
  async listWalkGroups(opts?: {
    /** Admin-only tenant focus; an admin without it sees every tenant's. */
    tenant?: string;
    signal?: AbortSignal;
  }): Promise<{ groups: WalkGroup[] }> {
    const q = opts?.tenant ? `?tenant=${encodeURIComponent(opts.tenant)}` : "";
    return jsonFetch<{ groups: WalkGroup[] }>(this.ctx, `/v1/_walk_groups${q}`, opts);
  }

  /** Create a walk group, or change how many of its walks run at once (1 to
   *  1000). It applies at once: raised, the next waiting walks start; lowered,
   *  none is stopped and none starts until fewer run. For an admin or a tenant
   *  operator; `tenant` is admin-only. Mirrors `PUT /v1/_walk_groups`. */
  async setWalkGroup(
    body: { name: string; max_running: number; tenant?: string },
    opts?: { signal?: AbortSignal },
  ): Promise<WalkGroup> {
    return putJSON<WalkGroup>(this.ctx, "/v1/_walk_groups", body, opts);
  }

  /** Remove a walk group. Refused with `code: "walk_group_in_use"` while walks
   *  of it run or wait, and `"walk_group_not_found"` when there is none. A team
   *  that still names it then starts no walk. Mirrors
   *  `DELETE /v1/_walk_groups`. */
  async deleteWalkGroup(
    name: string,
    opts?: {
      /** Admin-only target tenant. */
      tenant?: string;
      signal?: AbortSignal;
    },
  ): Promise<void> {
    const params = new URLSearchParams({ name });
    if (opts?.tenant) params.set("tenant", opts.tenant);
    return deleteRequest(this.ctx, `/v1/_walk_groups?${params.toString()}`, opts);
  }

  /** The timed no-trace overrides in force: agents whose runs are being
   *  stored although they normally store none. An admin sees every tenant's
   *  (or one with `tenant`); a tenant operator sees its own. Mirrors
   *  `GET /v1/_retention/overrides`. */
  async listRetentionOverrides(opts?: {
    /** Admin-only tenant focus; ignored for a tenant operator. */
    tenant?: string;
    signal?: AbortSignal;
  }): Promise<{ overrides: RetentionOverride[] }> {
    const q = opts?.tenant ? `?tenant=${encodeURIComponent(opts.tenant)}` : "";
    return jsonFetch<{ overrides: RetentionOverride[] }>(this.ctx, `/v1/_retention/overrides${q}`, opts);
  }

  /** Store the runs of one no-trace agent until `until`, to debug it. At
   *  most 24 hours ahead; setting one replaces the last. It lifts a mode
   *  that came from the agent's definition or the run request, never one a
   *  token requires. Audited. `tenant` is admin-only: a tenant operator's
   *  override is always for its own tenant. Mirrors
   *  `PUT /v1/_retention/overrides`. */
  async setRetentionOverride(
    body: { agent: string; until: string | Date; tenant?: string },
    opts?: { signal?: AbortSignal },
  ): Promise<RetentionOverride> {
    const until = body.until instanceof Date ? body.until.toISOString() : body.until;
    const wire: Record<string, unknown> = { agent: body.agent, until };
    if (body.tenant !== undefined) wire.tenant = body.tenant;
    return putJSON<RetentionOverride>(this.ctx, "/v1/_retention/overrides", wire, opts);
  }

  /** End an agent's no-trace override before it runs out. Clearing one that
   *  is not there is not an error. Mirrors
   *  `DELETE /v1/_retention/overrides`. */
  async clearRetentionOverride(
    agent: string,
    opts?: {
      /** Admin-only target tenant; ignored for a tenant operator. */
      tenant?: string;
      signal?: AbortSignal;
    },
  ): Promise<void> {
    const params = new URLSearchParams({ agent });
    if (opts?.tenant) params.set("tenant", opts.tenant);
    return deleteRequest(this.ctx, `/v1/_retention/overrides?${params.toString()}`, opts);
  }

  /** A tenant's own trace export: its policy (null when it has none) and how
   *  the export is going on the replica that answered. An admin names the
   *  tenant with `tenant`; a tenant operator always gets its own. Throws a
   *  404 `feature_disabled` while the operator has not enabled tenant trace
   *  export. Mirrors `GET /v1/_telemetry`. */
  async getTelemetry(opts?: {
    /** Admin-only target tenant; ignored for a tenant operator. */
    tenant?: string;
    signal?: AbortSignal;
  }): Promise<TenantTelemetryResult> {
    const q = opts?.tenant ? `?tenant=${encodeURIComponent(opts.tenant)}` : "";
    return jsonFetch<TenantTelemetryResult>(this.ctx, `/v1/_telemetry${q}`, opts);
  }

  /** Store the tenant's telemetry export policy (traces, metrics or both),
   *  replacing the last. Headers are named by a tenant credential, never sent
   *  here. Audited. Mirrors `PUT /v1/_telemetry`. */
  async setTelemetry(
    policy: TenantTelemetryPolicyInput,
    opts?: {
      /** Admin-only target tenant; ignored for a tenant operator. */
      tenant?: string;
      signal?: AbortSignal;
    },
  ): Promise<TenantTelemetryResult> {
    // Built field by field: the server refuses unknown body fields, so a key
    // smuggled in through a cast must not reach it. `sampler_ratio: 0` is
    // kept, because 0 is a ratio the server checks and absent takes its default.
    const wire: Record<string, unknown> = { endpoint: policy.endpoint };
    if (policy.protocol !== undefined) wire.protocol = policy.protocol;
    if (policy.headers_credential !== undefined) wire.headers_credential = policy.headers_credential;
    if (policy.signals !== undefined) wire.signals = policy.signals;
    if (policy.sampler_ratio !== undefined) wire.sampler_ratio = policy.sampler_ratio;
    if (policy.content_capture !== undefined) wire.content_capture = policy.content_capture;
    if (policy.content_max_chars !== undefined) wire.content_max_chars = policy.content_max_chars;
    if (opts?.tenant) wire.tenant = opts.tenant;
    return putJSON<TenantTelemetryResult>(this.ctx, "/v1/_telemetry", wire, signalOpts(opts));
  }

  /** Stop the tenant's trace export and drop its policy. Deleting one that is
   *  not there is not an error: `deleted` says whether there was one. Unlike
   *  most deletes it answers 200 with the result. Mirrors
   *  `DELETE /v1/_telemetry`. */
  async deleteTelemetry(opts?: {
    /** Admin-only target tenant; ignored for a tenant operator. */
    tenant?: string;
    signal?: AbortSignal;
  }): Promise<TenantTelemetryResult> {
    const q = opts?.tenant ? `?tenant=${encodeURIComponent(opts.tenant)}` : "";
    return deleteJSON<TenantTelemetryResult>(this.ctx, `/v1/_telemetry${q}`, opts);
  }

  /** Send one synthetic span to the stored destination and answer, once it
   *  is done, with what happened (`test`). Mirrors
   *  `POST /v1/_telemetry:test`. */
  async testTelemetry(opts?: {
    /** Admin-only target tenant; ignored for a tenant operator. */
    tenant?: string;
    signal?: AbortSignal;
  }): Promise<TenantTelemetryResult> {
    const q = opts?.tenant ? `?tenant=${encodeURIComponent(opts.tenant)}` : "";
    return postJSON<TenantTelemetryResult>(this.ctx, `/v1/_telemetry:test${q}`, undefined, signalOpts(opts));
  }

  /** The model configuration of a tenant, or of the deployment: the layer and
   *  its revision, what runs resolve against and which layer each entry comes
   *  from, the providers and whose key each would use, and where each agent
   *  runs. For an admin or a tenant operator. Mirrors
   *  `GET /v1/_model_config`. */
  async getModelConfig(opts?: ModelConfigTarget): Promise<ModelConfigResult> {
    return jsonFetch<ModelConfigResult>(this.ctx, `/v1/_model_config${modelConfigQuery(opts)}`, opts);
  }

  /** Change the layer; the next run uses it. Try it first with `dryRun`, which
   *  stores nothing and answers with the agents that would move (`moves`) and
   *  what may go wrong (`warnings`). A save needs `baseRevision`, the revision
   *  the change was made from: when someone saved since, it throws with code
   *  `revision_conflict` (409) and nothing is stored. A change the rules refuse
   *  throws InvalidArgumentError with each entry in `problems`. Audited.
   *  Mirrors `PATCH /v1/_model_config`. */
  async updateModelConfig(
    patch: ModelConfigPatch,
    opts: ModelConfigTarget & ({ baseRevision: number; dryRun?: boolean } | { dryRun: true; baseRevision?: number }),
  ): Promise<ModelConfigResult> {
    const body: Record<string, unknown> = { patch };
    if (opts.baseRevision !== undefined) body.base_revision = opts.baseRevision;
    if (opts.dryRun) body.dry_run = true;
    return patchJSON<ModelConfigResult>(this.ctx, `/v1/_model_config${modelConfigQuery(opts)}`, body, signalOpts(opts));
  }

  /** Empty the layer: everything is inherited again. It can be undone with
   *  `restoreModelConfig`. Mirrors `DELETE /v1/_model_config`. */
  async deleteModelConfig(opts?: ModelConfigTarget & { baseRevision?: number; dryRun?: boolean }): Promise<ModelConfigResult> {
    const q = modelConfigQuery(opts, {
      base_revision: opts?.baseRevision === undefined ? undefined : String(opts.baseRevision),
      dry_run: opts?.dryRun ? "true" : undefined,
    });
    return deleteJSON<ModelConfigResult>(this.ctx, `/v1/_model_config${q}`, signalOpts(opts));
  }

  /** The layer's history, newest first, in `revisions`; with `revision`, that
   *  one alone and its document. Mirrors `GET /v1/_model_config/revisions`. */
  async listModelConfigRevisions(opts?: ModelConfigTarget & { revision?: number }): Promise<ModelConfigResult> {
    const q = modelConfigQuery(opts, { revision: opts?.revision === undefined ? undefined : String(opts.revision) });
    return jsonFetch<ModelConfigResult>(this.ctx, `/v1/_model_config/revisions${q}`, opts);
  }

  /** Go back to an earlier revision, stored as a new one. Mirrors
   *  `POST /v1/_model_config:restore`. */
  async restoreModelConfig(
    revision: number,
    opts?: ModelConfigTarget & { baseRevision?: number; dryRun?: boolean },
  ): Promise<ModelConfigResult> {
    const body: Record<string, unknown> = { revision };
    if (opts?.baseRevision !== undefined) body.base_revision = opts.baseRevision;
    if (opts?.dryRun) body.dry_run = true;
    return postJSON<ModelConfigResult>(this.ctx, `/v1/_model_config:restore${modelConfigQuery(opts)}`, body, signalOpts(opts));
  }

  /** Send one short prompt to a model on the key the tenant's runs would use: a
   *  real, charged call, at most one every 10 seconds per tenant (429
   *  `rate_limited`). Without `provider`, `model` is an alias. A model that
   *  fails is an answer with `ok: false`, not an exception. Mirrors
   *  `POST /v1/_model_config:test`. */
  async testModel(target: { provider?: string; model: string }, opts?: ModelConfigTarget): Promise<ModelConfigTest> {
    const body: Record<string, unknown> = { model: target.model };
    if (target.provider !== undefined) body.provider = target.provider;
    const res = await postJSON<ModelConfigResult>(this.ctx, `/v1/_model_config:test${modelConfigQuery(opts)}`, body, signalOpts(opts));
    return res.test!;
  }

  /** The models a provider lists on the key the tenant's runs would use, less
   *  what the tenant's policy keeps from it. `listProviderModels` is the
   *  operator's own listing, for an admin. Mirrors
   *  `GET /v1/_model_config/providers/{id}/models`. */
  async listModelConfigProviderModels(provider: string, opts?: ModelConfigTarget): Promise<string[]> {
    const res = await jsonFetch<ModelConfigResult>(
      this.ctx,
      `/v1/_model_config/providers/${encodeURIComponent(provider)}/models${modelConfigQuery(opts)}`,
      opts,
    );
    return res.models ?? [];
  }

  /** Set what a tenant may change, replacing the last; `null` takes the
   *  tenant's own policy away. A field left out keeps the deployment's value.
   *  For an admin. Mirrors `PUT /v1/_model_config/policy`. */
  async setModelConfigPolicy(
    policy: Partial<ModelConfigPolicy> | null,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<ModelConfigResult> {
    return putJSON<ModelConfigResult>(this.ctx, `/v1/_model_config/policy${modelConfigQuery(opts)}`, { policy }, signalOpts(opts));
  }

  /** Ask a decision model typed questions (`choice` / `noul` / `score`) about
   *  `state` and get each answer with its probabilities. A decision model does
   *  not write: there is no reply to parse and the call costs a few output
   *  tokens. No run is involved; the tokens are charged to the caller and count
   *  against its token budget. Mirrors `POST /v1/_decide`.
   *
   *  A refusal throws with the decision's own code on `e.code` and the HTTP
   *  status on `e.status`: 400 `invalid_input` / `bad_question` / `bad_options`
   *  / `too_many_questions` / `model_not_allowed`, 403
   *  `operator_key_restricted`, 413 `prompt_too_large`, 429
   *  `token_limit_exceeded`, 502 `model_not_found` / `call_failed`, 503
   *  `decision_not_configured`, 504 `timeout`. Branch on the code: apart from
   *  `PromptTooLargeError` (413) and `TokenLimitExceededError` (429), the
   *  error class follows the status alone, and a status is shared with
   *  unrelated conditions. */
  async decide(
    req: DecideRequest,
    opts?: { signal?: AbortSignal },
  ): Promise<DecideResponse> {
    const body: Record<string, unknown> = {
      state: req.state,
      questions: req.questions,
    };
    if (req.model !== undefined) body.model = req.model;
    return postJSON<DecideResponse>(this.ctx, "/v1/_decide", body, opts);
  }

  /** The decision models a {@link decide} call may name, with each one's
   *  limits, and the default. Throws with `code: "decision_not_configured"`
   *  (503) on a deployment that declares none. Mirrors `GET /v1/_decide/models`. */
  async listDecisionModels(opts?: {
    signal?: AbortSignal;
  }): Promise<DecisionModelsResponse> {
    return jsonFetch<DecisionModelsResponse>(this.ctx, "/v1/_decide/models", opts);
  }

  /** Evaluate math exactly with the Calc tool, outside a run (RFC GY):
   *  arithmetic, rounding, powers, logarithms, trigonometry, combinatorics,
   *  lists, units, statistics, matrices, finance and dates. A pure function
   *  of its input: it reads and writes no stored data. Any token may call it
   *  except one held to the run plane (403); each call takes one from the
   *  token's run rate (429, {@link RateLimitedError}). Mirrors
   *  `POST /v1/_calc`.
   *
   *  `"0.1 + 0.2"` is exactly `0.3` (`exact: true`). Read `text` for the
   *  exact digits: `result` has been through `JSON.parse`, which rounds an
   *  integer past 2^53.
   *
   *  A refusal of the expression throws {@link CalcError} with the tool's
   *  code on `e.code`, plus `e.hint`, `e.pos` and `e.category`. */
  async calc(input: CalcInput, opts?: { signal?: AbortSignal }): Promise<CalcResult> {
    const resp = await this.ctx.fetchImpl(`${this.ctx.baseUrl}/v1/_calc`, {
      method: "POST",
      headers: { ...authHeaders(this.ctx), "Content-Type": "application/json" },
      body: JSON.stringify(input),
      signal: opts?.signal,
    });
    if (!resp.ok) {
      await raiseFromCalcResponse(resp);
    }
    return (await resp.json()) as CalcResult;
  }

  /** Read `input` aloud: Markdown or plain text in, audio out, whole. The
   *  deployment normalises the Markdown (no "asterisk", no URLs), cuts the
   *  text, speaks it with the language's voice and joins the pieces. No run
   *  is involved; each engine request is charged to the caller. Mirrors
   *  `POST /v1/audio/speech`.
   *
   *  Under load a request waits for the engine rather than being refused, so
   *  show progress and pass `signal` for a cancel. A refusal throws with the
   *  code on `e.code`: 400 `speech_encode_not_configured` (a format the
   *  deployment does not make — pick from {@link speechInfo}'s `formats`) /
   *  `unsupported_voice` / `unsupported_language` / `empty_input` /
   *  `model_not_allowed`, 403 (scope, access control, a token limited to
   *  certain agents), 413 `input_too_long`, 429 `token_limit_exceeded`, 502
   *  `speech_failed`, 503 `speech_not_configured`. */
  async speech(input: string, opts?: SpeechOptions): Promise<SpeechResult> {
    const body: Record<string, unknown> = { input };
    if (opts?.language !== undefined) body.language = opts.language;
    if (opts?.voice !== undefined) body.voice = opts.voice;
    if (opts?.format !== undefined) body.response_format = opts.format;
    if (opts?.model !== undefined) body.model = opts.model;
    const headers: Record<string, string> = { "Content-Type": "application/json" };
    if (this.ctx.authToken) headers.Authorization = `Bearer ${this.ctx.authToken}`;
    const resp = await this.ctx.fetchImpl(`${this.ctx.baseUrl}/v1/audio/speech`, {
      method: "POST",
      headers,
      body: JSON.stringify(body),
      signal: opts?.signal,
    });
    if (!resp.ok) {
      await raiseFromResponse(resp);
    }
    const num = (name: string): number | undefined => {
      const v = resp.headers.get(name);
      if (v === null || v === "") return undefined;
      const n = Number(v);
      return Number.isFinite(n) ? n : undefined;
    };
    return {
      bytes: new Uint8Array(await resp.arrayBuffer()),
      contentType: resp.headers.get("Content-Type") ?? "",
      language: resp.headers.get("X-Loomcycle-Speech-Language") ?? undefined,
      voice: resp.headers.get("X-Loomcycle-Speech-Voice") ?? undefined,
      seconds: num("X-Loomcycle-Speech-Seconds"),
      chars: num("X-Loomcycle-Speech-Chars"),
      pieces: num("X-Loomcycle-Speech-Pieces"),
    };
  }

  /** Transcribe a recording. A PCM WAV of any length is cut by the deployment;
   *  a browser's own `audio/webm` / `audio/mp4` is taken when the deployment
   *  converts or its engine reads the type whole (see {@link speechInfo}'s
   *  `accepts`). No run is involved; each engine request is charged to the
   *  caller. Mirrors `POST /v1/audio/transcriptions`.
   *
   *  The body is `FormData` and no `Content-Type` is set, so the runtime
   *  writes the multipart boundary. Under load a request waits for the engine
   *  rather than being refused. A refusal throws with the code on `e.code`:
   *  400 `unreadable_audio` / `unsupported_language` / `model_not_allowed`,
   *  403, 413 `request_too_large` / `audio_too_large` / `audio_too_long`, 415
   *  `unsupported_media_type`, 429 `token_limit_exceeded`, 502
   *  `transcription_failed`, 503 `transcription_not_configured`. */
  async transcribe(file: Blob | Uint8Array, opts?: TranscribeOptions): Promise<TranscribeResult> {
    const type = opts?.contentType ?? (file instanceof Blob ? file.type : "") ?? "";
    const blob =
      file instanceof Blob && (opts?.contentType === undefined || opts.contentType === file.type)
        ? file
        : new Blob([file as BlobPart], type ? { type } : undefined);
    const form = new FormData();
    if (opts?.model !== undefined) form.append("model", opts.model);
    if (opts?.language !== undefined) form.append("language", opts.language);
    if (opts?.prompt !== undefined) form.append("prompt", opts.prompt);
    if (opts?.format !== undefined) form.append("response_format", opts.format);
    form.append("file", blob, opts?.filename ?? recordingName(type));
    const headers: Record<string, string> = { Accept: "application/json" };
    if (this.ctx.authToken) headers.Authorization = `Bearer ${this.ctx.authToken}`;
    const resp = await this.ctx.fetchImpl(`${this.ctx.baseUrl}/v1/audio/transcriptions`, {
      method: "POST",
      headers,
      body: form,
      signal: opts?.signal,
    });
    if (!resp.ok) {
      await raiseFromResponse(resp);
    }
    return (await resp.json()) as TranscribeResult;
  }

  /** What a client needs to draw its voice controls: per direction, whether
   *  this caller may use it, the languages and voices, the formats, the types
   *  a recording may be, and the caps. A direction that is off, or that this
   *  caller may not use, is `{ enabled: false }`. Mirrors `GET /v1/_speech`. */
  async speechInfo(opts?: { signal?: AbortSignal }): Promise<SpeechInfo> {
    return jsonFetch<SpeechInfo>(this.ctx, "/v1/_speech", opts);
  }

  /** Read the full event log for a session. Each entry has seq,
   *  run_id, ts_ns, type, event (the providers.Event payload). */
  async getTranscript(
    sessionId: string,
    opts?: { signal?: AbortSignal },
  ): Promise<TranscriptResponse> {
    return jsonFetch<TranscriptResponse>(
      this.ctx,
      `/v1/sessions/${encodeURIComponent(sessionId)}/transcript`,
      opts,
    );
  }

  /** Liveness probe. Unauthenticated. Returns build info + uptime.
   *  Hits /healthz, not /v1/. */
  async health(opts?: { signal?: AbortSignal }): Promise<HealthResponse> {
    return jsonFetch<HealthResponse>(this.ctx, "/healthz", opts);
  }

  /** List known users with running-count summary. Drives the Web UI's
   *  user picker. Tenant-scoped server-side since v0.17.0 (RFC L): a
   *  tenant principal sees only its own tenant's users; an admin sees all,
   *  or focuses one tenant via `tenant` (?tenant=). */
  async listUsers(opts?: {
    tenant?: string;
    signal?: AbortSignal;
  }): Promise<ListUsersResponse> {
    const q = opts?.tenant ? `?tenant=${encodeURIComponent(opts.tenant)}` : "";
    return jsonFetch<ListUsersResponse>(this.ctx, `/v1/_users${q}`, opts);
  }

  // ---- RFC BX Phase 2: tenant-owned users + delegated per-user tokens (v1.50.0+) ----
  //
  // A tenant operator (substrate:tenant) manages the first-class users in its
  // OWN tenant and mints/lists/revokes bearer tokens for them. The tenant is
  // server-derived from the authenticated principal. `opts.tenant` (sent as
  // ?tenant=) names another only for an admin token, and for an `auth:manage`
  // credential, which must name one (400 `tenant_required` otherwise); a
  // tenant operator always acts in its own tenant. Requires a persistent store
  // (503 otherwise).

  /** Register a first-class user in the caller's own tenant. `access_mode`
   *  defaults to "tenant" (collaborates on tenant-shared primitives);
   *  "isolated" confines the member to its own user scope. 409 on a duplicate
   *  (tenant, subject). */
  async createUser(
    body: CreateUserBody,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<UserRecord> {
    return postJSON<UserRecord>(this.ctx, this.aclPath("/v1/_users", opts?.tenant), body, {
      signal: opts?.signal,
    });
  }

  /** Patch mutable fields on a user in the caller's own tenant. An omitted key
   *  leaves the column unchanged. Disabling a user (status:"disabled") also
   *  revokes its delegated tokens server-side. A pending user is activated by
   *  {@link approveUser}, not here (409 `use_approve`). Cross-tenant target →
   *  404. */
  async updateUser(
    subject: string,
    body: UpdateUserBody,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<UserRecord> {
    return patchJSON<UserRecord>(
      this.ctx,
      this.aclPath(`/v1/_users/${encodeURIComponent(subject)}`, opts?.tenant),
      body,
      { signal: opts?.signal },
    );
  }

  /** Delete the user identity row in the caller's own tenant (204). Its
   *  delegated tokens are retired first so the bearer cannot outlive the row.
   *  Owned data (runs / sessions / memory) is left intact — this is not
   *  erasure ({@link erasureExecute}). Cross-tenant target → 404. */
  async deleteUser(
    subject: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<void> {
    return deleteRequest(
      this.ctx,
      this.aclPath(`/v1/_users/${encodeURIComponent(subject)}`, opts?.tenant),
      { signal: opts?.signal },
    );
  }

  // ---- RFC IP: guests — users of another tenant who work in this one ----
  //
  // For a tenant operator of the admitting tenant, or an admin (`opts.tenant`).
  // Every call is a 404 while the deployment lists no guest source
  // (`auth.guests.sources`).

  /** The tenant's guest memberships that were not ended
   *  (`GET /v1/_users/guests`). */
  async listGuests(opts?: { tenant?: string; signal?: AbortSignal }): Promise<GuestsResponse> {
    return jsonFetch<GuestsResponse>(this.ctx, this.aclPath("/v1/_users/guests", opts?.tenant), opts);
  }

  /** Admit a user of another tenant as a guest (`POST /v1/_users/guests`). 403
   *  `guest_source_not_allowed` when their tenant is not a source, 404
   *  `home_user_not_found` when no active user of it can be a guest, 409
   *  `guest_exists` when they already are one here. */
  async admitGuest(
    body: AdmitGuestBody,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<Guest> {
    return postJSON<Guest>(this.ctx, this.aclPath("/v1/_users/guests", opts?.tenant), body, {
      signal: opts?.signal,
    });
  }

  /** Change a guest's groups, expiry or note
   *  (`PATCH /v1/_users/guests/{subject}`). 404 `guest_not_found` once the
   *  membership is over: admit the person again instead. */
  async updateGuest(
    subject: string,
    body: UpdateGuestBody,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<Guest> {
    return patchJSON<Guest>(
      this.ctx,
      this.aclPath(`/v1/_users/guests/${encodeURIComponent(subject)}`, opts?.tenant),
      body,
      { signal: opts?.signal },
    );
  }

  /** End a guest's membership (`DELETE /v1/_users/guests/{subject}`, 204): its
   *  tokens and app sign-ins stop and its runs are cancelled. The user row
   *  stays, disabled. Safe to repeat. */
  async removeGuest(
    subject: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<void> {
    return deleteRequest(
      this.ctx,
      this.aclPath(`/v1/_users/guests/${encodeURIComponent(subject)}`, opts?.tenant),
      { signal: opts?.signal },
    );
  }

  // ---- RFC IV: gate invitations — a person invited to an OIDC gate by address ----
  //
  // For a tenant operator, or an admin (`opts.tenant`). The first sign-in that
  // proves the address binds the person's provider account to the invited
  // user; the address is not asked again. loomcycle sends no mail.

  /** The tenant's gate invitations that were neither used nor ended
   *  (`GET /v1/_users/invitations`); `all: true` adds the rest. */
  async listGateInvitations(
    opts?: { tenant?: string; all?: boolean; signal?: AbortSignal },
  ): Promise<GateInvitationsResponse> {
    const path = this.aclPath("/v1/_users/invitations", opts?.tenant, opts?.all ? { all: "1" } : undefined);
    return jsonFetch<GateInvitationsResponse>(this.ctx, path, opts);
  }

  /** Invite a person to an identity gate by address
   *  (`POST /v1/_users/invitations`), as an existing user (`subject`) or a new
   *  one (`create`). 400 `gate_takes_no_invitations` when the gate's identity
   *  map does not set `invitations: true`, 409 `invite_exists` when the address
   *  has a live invitation there, 409 `identity_exists` when the user is linked
   *  at the gate already. */
  async createGateInvitation(
    body: CreateGateInvitationBody,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<GateInvitation> {
    return postJSON<GateInvitation>(this.ctx, this.aclPath("/v1/_users/invitations", opts?.tenant), body, {
      signal: opts?.signal,
    });
  }

  /** End an invitation (`DELETE /v1/_users/invitations/{id}`, 204). Safe to
   *  repeat; 409 `invite_used` when the person signed in with it. */
  async endGateInvitation(
    id: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<void> {
    return deleteRequest(
      this.ctx,
      this.aclPath(`/v1/_users/invitations/${encodeURIComponent(id)}`, opts?.tenant),
      { signal: opts?.signal },
    );
  }

  /** The tenants the caller can work in (`GET /v1/_me/tenants`): the home
   *  tenant first, then those that admitted them as a guest. An app builds its
   *  tenant picker from it. 404 while the deployment has guests off; 403
   *  `subject_required` for a credential that names no person. */
  async listMyTenants(opts?: { signal?: AbortSignal }): Promise<MyTenantsResponse> {
    return jsonFetch<MyTenantsResponse>(this.ctx, "/v1/_me/tenants", opts);
  }

  /** Approve a user awaiting approval: `pending` → `active`
   *  (`POST /v1/_users/{subject}/approve`). A sign-in gate configured with
   *  `new_user.status: pending` provisions people who can sign in but are
   *  refused everything until this call. Returns the updated record. 409
   *  `not_pending` for a user that is not pending; 404 for an unknown or
   *  cross-tenant subject. An `auth:manage` credential may approve only a user
   *  at its floor (403 `target_beyond_floor`). */
  async approveUser(
    subject: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<UserRecord> {
    return postJSON<UserRecord>(
      this.ctx,
      this.aclPath(`/v1/_users/${encodeURIComponent(subject)}/approve`, opts?.tenant),
      undefined,
      { signal: opts?.signal },
    );
  }

  /** The identity-provider accounts a user signs in with
   *  (`GET /v1/_users/{subject}/identities`): one row per linked gate, never a
   *  secret, and the accounts that were unlinked. A user reads its own; a
   *  tenant operator or an admin reads any in the tenant. Password-gate
   *  logins, with whether a password and an authenticator are set, are
   *  {@link listGateIdentities}. */
  async listUserIdentities(
    subject: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<UserIdentitiesResponse> {
    return jsonFetch<UserIdentitiesResponse>(
      this.ctx,
      this.aclPath(`/v1/_users/${encodeURIComponent(subject)}/identities`, opts?.tenant),
      opts,
    );
  }

  /** Unlink one identity-provider account from a user
   *  (`DELETE /v1/_users/{subject}/identities/{gate}`, 204). Web UI
   *  sessions, app sign-ins and tokens made through it end. The provider
   *  account stays out until it is linked again, by the user signed in another
   *  way or by an operator. For a tenant operator or an admin;
   *  a user unlinking its own account must do it from a recently
   *  signed-in Web UI session, so a bearer is refused (403
   *  `link_needs_own_session`), and cannot unlink one a SCIM gate manages at
   *  all (403 `scim_account`). A password gate's login is removed with
   *  {@link removeGateCredentials} instead (409 `password_gate`). 404
   *  `identity_not_found` when no account of that gate is linked. */
  async unlinkUserIdentity(
    subject: string,
    gate: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<void> {
    return deleteRequest(
      this.ctx,
      this.aclPath(
        `/v1/_users/${encodeURIComponent(subject)}/identities/${encodeURIComponent(gate)}`,
        opts?.tenant,
      ),
      { signal: opts?.signal },
    );
  }

  /** The apps a user is signed in to through loomcycle's OAuth authorization
   *  server (`GET /v1/_users/{subject}/app-sign-ins`): client, gate, created,
   *  last used and expiry — never a token. For a tenant operator (an admin
   *  names the tenant with `opts.tenant`); 404 `user_not_found` for an
   *  unknown or cross-tenant subject. */
  async listUserAppSignIns(
    subject: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<AppSignInsResponse> {
    return jsonFetch<AppSignInsResponse>(
      this.ctx,
      this.aclPath(`/v1/_users/${encodeURIComponent(subject)}/app-sign-ins`, opts?.tenant),
      opts,
    );
  }

  /** End one of a user's app sign-ins
   *  (`DELETE /v1/_users/{subject}/app-sign-ins/{family_id}`, 204): the app's
   *  refresh token and every access token issued through it stop working, on
   *  every replica. 404 `app_sign_in_not_found` for a family that is not a
   *  live sign-in of that user. */
  async endUserAppSignIn(
    subject: string,
    familyId: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<void> {
    return deleteRequest(
      this.ctx,
      this.aclPath(
        `/v1/_users/${encodeURIComponent(subject)}/app-sign-ins/${encodeURIComponent(familyId)}`,
        opts?.tenant,
      ),
      { signal: opts?.signal },
    );
  }

  /** The apps the caller itself is signed in to (`GET /v1/_me/app-sign-ins`).
   *  Any signed-in principal; 403 `subject_required` for a credential that
   *  names no person. */
  async listMyAppSignIns(opts?: { signal?: AbortSignal }): Promise<AppSignInsResponse> {
    return jsonFetch<AppSignInsResponse>(this.ctx, "/v1/_me/app-sign-ins", opts);
  }

  /** Sign the caller out of one app (`DELETE /v1/_me/app-sign-ins/{family_id}`,
   *  204). 404 `app_sign_in_not_found` for a family that is not the caller's
   *  own live sign-in. */
  async endMyAppSignIn(familyId: string, opts?: { signal?: AbortSignal }): Promise<void> {
    return deleteRequest(this.ctx, `/v1/_me/app-sign-ins/${encodeURIComponent(familyId)}`, {
      signal: opts?.signal,
    });
  }

  /** Sign in through the server's device gate (RFC 8628): shows the person a
   *  code through `onPrompt`, polls until they approve it in a signed-in Web
   *  UI session (`/ui/device`), and returns the token issued to them. The
   *  token is the approver's own member token, at most the device gate's
   *  `token_ttl` and never past the approving session or the credential it
   *  was made from. Sends no bearer: a client constructed without one can
   *  call it. Throws {@link DeviceLoginError} when the login is denied,
   *  expires, or the server refuses it; 404 `device_login_disabled` when no
   *  device gate is configured. */
  async deviceLogin(opts: DeviceLoginOptions): Promise<DeviceLoginResult> {
    return deviceLogin(this.ctx, opts);
  }

  // ---- RFC FA: sign-in gates + the password gate's management API ----
  //
  // Invitations, reset links, credential removal, login renames and a user's
  // logins at a password gate, addressed by the gate's configured name. None
  // takes a password: the person sets their own through the link. A tenant
  // operator manages its own tenant, an admin any (`opts.tenant`, defaulting
  // to its own), and an `auth:manage` credential any tenant it names — it
  // must name one (400 `tenant_required`) and is held to the gate's new-user
  // floor. A gate that is not a password gate is a 404 `gate_not_found`.
  // Requires a persistent store (503 otherwise).

  /** Every configured sign-in gate (`GET /v1/_authgate`): kind, label,
   *  whether a browser can sign in through it, its identity map and an
   *  external gate's key fingerprint and removal timing — never key
   *  material. **Admin token only.** `probe: true` also fetches each
   *  external gate's discovery document (bounded) and compares it with the
   *  registration. */
  async listAuthGates(opts?: {
    probe?: boolean;
    signal?: AbortSignal;
  }): Promise<AuthGateListResponse> {
    const q = opts?.probe ? "?probe=1" : "";
    return jsonFetch<AuthGateListResponse>(this.ctx, `/v1/_authgate${q}`, opts);
  }

  /** Invite a person to sign in through a password gate
   *  (`POST /v1/_authgate/{gate}/invites`). Without `subject` the invite
   *  makes a new user, at the gate's new-user floor unless the gate is
   *  trusted; with one it gives that existing user a login (409
   *  `credential_exists` if it has one — issue a reset instead). Returns the
   *  one-time link, shown once. */
  async createInvite(
    gate: string,
    body: CreateInviteBody,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<CreatedInvite> {
    return postJSON<CreatedInvite>(
      this.ctx,
      `/v1/_authgate/${encodeURIComponent(gate)}/invites`,
      withTenant(body, opts?.tenant),
      { signal: opts?.signal },
    );
  }

  /** A password gate's invites in the tenant, live and past
   *  (`GET /v1/_authgate/{gate}/invites`), never their codes. An admin naming
   *  no tenant lists every tenant's. */
  async listInvites(
    gate: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<AuthInviteListResponse> {
    return jsonFetch<AuthInviteListResponse>(
      this.ctx,
      this.aclPath(`/v1/_authgate/${encodeURIComponent(gate)}/invites`, opts?.tenant),
      opts,
    );
  }

  /** Revoke a live invite (`DELETE /v1/_authgate/{gate}/invites/{id}`, 204).
   *  409 `invite_not_live` when it was already redeemed, revoked or expired;
   *  another tenant's invite is a 404. */
  async revokeInvite(
    gate: string,
    inviteId: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<void> {
    return deleteRequest(
      this.ctx,
      this.aclPath(
        `/v1/_authgate/${encodeURIComponent(gate)}/invites/${encodeURIComponent(inviteId)}`,
        opts?.tenant,
      ),
      { signal: opts?.signal },
    );
  }

  /** Issue a one-time link that sets a new password for a user with a login
   *  at the gate (`POST /v1/_authgate/{gate}/resets`). A user with an
   *  authenticator still needs a code from it. Completing the reset ends the
   *  user's sessions from the old password and retires its delegated tokens.
   *  404 `login_not_found` when the user has no login at the gate.
   *  `opts.app` names an app client whose name, logo and accent the reset
   *  page shows (400 `invalid_app` unless it serves the tenant). */
  async createPasswordReset(
    gate: string,
    subject: string,
    opts?: { tenant?: string; app?: string; signal?: AbortSignal },
  ): Promise<CreatedPasswordReset> {
    return postJSON<CreatedPasswordReset>(
      this.ctx,
      `/v1/_authgate/${encodeURIComponent(gate)}/resets`,
      withTenant(opts?.app ? { subject, app: opts.app } : { subject }, opts?.tenant),
      { signal: opts?.signal },
    );
  }

  /** Remove a user's password, authenticator and recovery codes at a gate
   *  (`DELETE /v1/_authgate/{gate}/credentials/{subject}`, 204). The login
   *  stays reserved, so a later {@link createPasswordReset} restores access. */
  async removeGateCredentials(
    gate: string,
    subject: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<void> {
    return deleteRequest(
      this.ctx,
      this.aclPath(
        `/v1/_authgate/${encodeURIComponent(gate)}/credentials/${encodeURIComponent(subject)}`,
        opts?.tenant,
      ),
      { signal: opts?.signal },
    );
  }

  /** Change the login a user signs in with at a gate
   *  (`PATCH /v1/_authgate/{gate}/logins/{subject}`). The subject does not
   *  change, so nothing the user owns moves. Returns the normalised login;
   *  409 `login_taken` when another user has it. */
  async renameGateLogin(
    gate: string,
    subject: string,
    login: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<{ subject: string; login: string }> {
    return patchJSON<{ subject: string; login: string }>(
      this.ctx,
      `/v1/_authgate/${encodeURIComponent(gate)}/logins/${encodeURIComponent(subject)}`,
      withTenant({ login }, opts?.tenant),
      { signal: opts?.signal },
    );
  }

  /** A user's logins at every gate, and whether it has a password and a
   *  confirmed authenticator (`GET /v1/_authgate/{gate}/identities`) — never
   *  a secret. `gate` must name a password gate. */
  async listGateIdentities(
    gate: string,
    subject: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<GateIdentitiesResponse> {
    return jsonFetch<GateIdentitiesResponse>(
      this.ctx,
      this.aclPath(`/v1/_authgate/${encodeURIComponent(gate)}/identities`, opts?.tenant, {
        subject,
      }),
      opts,
    );
  }

  /** Whether the tenant has, or ever had, a user and whether an owner invite
   *  is live (`GET /v1/_authgate/{gate}/tenant-status`) — what deciding on an
   *  owner invite needs, and nothing about who the users are. */
  async getGateTenantStatus(
    gate: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<GateTenantStatus> {
    return jsonFetch<GateTenantStatus>(
      this.ctx,
      this.aclPath(`/v1/_authgate/${encodeURIComponent(gate)}/tenant-status`, opts?.tenant),
      opts,
    );
  }

  /** A user's memberships among the gate's `manager_groups`
   *  (`GET /v1/_authgate/{gate}/users/{subject}/groups`, RFC HT D6) — for a
   *  website reconciling its roles. Names no other group. */
  async listGateUserGroups(
    gate: string,
    subject: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<GateUserGroupsResponse> {
    return jsonFetch<GateUserGroupsResponse>(
      this.ctx,
      this.aclPath(
        `/v1/_authgate/${encodeURIComponent(gate)}/users/${encodeURIComponent(subject)}/groups`,
        opts?.tenant,
      ),
      opts,
    );
  }

  /** Add a user to one of the gate's `manager_groups`
   *  (`PUT /v1/_authgate/{gate}/users/{subject}/groups/{group}`, RFC HT D6).
   *  Idempotent: `changed` is false when it was already a member. 403
   *  `beyond_floor` for a group the gate does not list, 409
   *  `manager_group_not_inert`, and for an `auth:manage` caller 403
   *  `target_beyond_floor` for a user above the gate's floor. */
  async addGateUserGroup(
    gate: string,
    subject: string,
    group: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<GateUserGroupChange> {
    return putJSON<GateUserGroupChange>(
      this.ctx,
      this.gateUserGroupPath(gate, subject, group, opts?.tenant),
      undefined,
      { signal: opts?.signal },
    );
  }

  /** Remove a user from one of the gate's `manager_groups`
   *  (`DELETE /v1/_authgate/{gate}/users/{subject}/groups/{group}`, RFC HT
   *  D6). Idempotent: `changed` is false when it was not a member. Refused as
   *  {@link addGateUserGroup} is. */
  async removeGateUserGroup(
    gate: string,
    subject: string,
    group: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<GateUserGroupChange> {
    return deleteJSON<GateUserGroupChange>(
      this.ctx,
      this.gateUserGroupPath(gate, subject, group, opts?.tenant),
      { signal: opts?.signal },
    );
  }

  private gateUserGroupPath(gate: string, subject: string, group: string, tenant?: string): string {
    return this.aclPath(
      `/v1/_authgate/${encodeURIComponent(gate)}/users/${encodeURIComponent(subject)}/groups/${encodeURIComponent(group)}`,
      tenant,
    );
  }

  /** Mint a bearer token for one of the caller's own ACTIVE users. The granted
   *  scopes are DERIVED server-side from the member's access_mode (never sent),
   *  and the plaintext `token` is returned exactly ONCE — store it now, it is
   *  never retrievable again. 404 for an unknown/cross-tenant subject; 409 for
   *  a disabled user.
   *
   *  `ttlSeconds` gives the token a fixed lifetime: it stops authenticating
   *  when that runs out, and the answer carries `expires_at`. It cannot run
   *  past the end of the token making the call. `name` labels it (stored as
   *  `u-<name>`).
   *  `maxActive` keeps at most that many of the user's tokens alive — the
   *  oldest beyond it are retired at once and listed in `retired`.
   *
   *  `agents` limits the token to starting those agents as top-level runs, and
   *  to the run endpoints: it is refused everywhere else (403
   *  `restricted_token`), and refused any other agent (403
   *  `agent_not_allowed`). An agent that a listed one spawns is not limited.
   *  An empty list is refused; omit the option for no limit.
   *
   *  `overrides` locks the per-run settings for runs the token starts, and
   *  for retunes it makes: `"none"` locks them all (model, provider, tier,
   *  effort, sampling, limits, output format and the rest), a list names the
   *  ones it may still set. A request that sets a locked one is refused with
   *  403 `override_not_allowed`.
   *
   *  `rate` bounds how often the token may start runs: `perMinute` runs a
   *  minute, with `burst` allowed at once from idle (default: `perMinute`).
   *  A start past the rate is refused with 429 `rate_limited` and a
   *  `Retry-After` header.
   *
   *  `purpose: "personal_worker"` mints the user's personal worker token
   *  instead (RFC GW P13): exactly `["workers:attach"]`, bound to the user,
   *  for `loomcycle worker --role workspace --personal`. The server needs
   *  `workspace.personal_workers` on (403 `personal_workers_off`), and only
   *  `ttlSeconds` and `name` go with it; any other option is refused (400).
   *
   *  With none of the options the request has no body, as before. */
  async mintUserToken(
    subject: string,
    opts?: {
      signal?: AbortSignal;
      ttlSeconds?: number;
      name?: string;
      maxActive?: number;
      agents?: string[];
      /** With `agents`: the off-run surfaces the token may still call, e.g.
       *  `["speech", "transcription"]` for a chat bridge that exchanges voice
       *  messages. Refused without `agents`; held to the caller's own. */
      surfaces?: TokenSurface[];
      overrides?: "none" | string[];
      rate?: { perMinute: number; burst?: number };
      /** `"none"`: every run the token starts is a no-trace run, whatever
       *  the request or the agent says. */
      retention?: "none";
      /** `"personal_worker"`: the user's personal worker token (RFC GW P13). */
      purpose?: "personal_worker";
    },
  ): Promise<MintedUserToken> {
    const body: Record<string, unknown> = {};
    if (opts?.ttlSeconds !== undefined) body.ttl_seconds = opts.ttlSeconds;
    if (opts?.name !== undefined) body.name = opts.name;
    if (opts?.maxActive !== undefined) body.max_active = opts.maxActive;
    if (opts?.agents !== undefined) body.agents = opts.agents;
    if (opts?.surfaces !== undefined) body.surfaces = opts.surfaces;
    if (opts?.overrides !== undefined) body.overrides = opts.overrides;
    if (opts?.rate !== undefined) {
      body.rate = { per_minute: opts.rate.perMinute, burst: opts.rate.burst };
    }
    if (opts?.retention !== undefined) body.retention = opts.retention;
    if (opts?.purpose !== undefined) body.purpose = opts.purpose;
    return postJSON<MintedUserToken>(
      this.ctx,
      `/v1/_users/${encodeURIComponent(subject)}/tokens`,
      Object.keys(body).length > 0 ? body : undefined,
      { signal: opts?.signal },
    );
  }

  /** List the caller's own user's delegated tokens — METADATA ONLY (never the
   *  plaintext or hash). `active` applies the auth-layer validity rule so a
   *  revoked token reads as inactive. */
  async listUserTokens(
    subject: string,
    opts?: { signal?: AbortSignal },
  ): Promise<ListUserTokensResponse> {
    return jsonFetch<ListUserTokensResponse>(
      this.ctx,
      `/v1/_users/${encodeURIComponent(subject)}/tokens`,
      opts,
    );
  }

  /** Revoke (retire, immediate) one of the caller's own user's delegated
   *  tokens by def_id. A def_id that is not this (tenant, subject)'s member
   *  token is an opaque 404. Returns {def_id, retired_at}. */
  async revokeUserToken(
    subject: string,
    defId: string,
    opts?: { signal?: AbortSignal },
  ): Promise<{ def_id: string; retired_at: string }> {
    return deleteJSON<{ def_id: string; retired_at: string }>(
      this.ctx,
      `/v1/_users/${encodeURIComponent(subject)}/tokens/${encodeURIComponent(defId)}`,
      opts,
    );
  }

  /** List the agents the caller may run (RFC BY, v1.51.0+), tiered by access
   *  mode: bundled/system always, the tenant's shared agents for a non-isolated
   *  caller, own reserved. Member-read (runs:read), so a delegated user token
   *  reaches it — the tiering is decided server-side from the caller's access
   *  mode. Lean entries (name + source); operator metadata stays in the
   *  Library. */
  async runnableAgents(opts?: {
    signal?: AbortSignal;
  }): Promise<RunnableAgentsResponse> {
    return jsonFetch<RunnableAgentsResponse>(
      this.ctx,
      "/v1/_runnable-agents",
      opts,
    );
  }

  /** Whoami — the authenticated principal (RFC L v0.17.0). Any
   *  authenticated bearer; returns its authoritative tenant / subject /
   *  scopes + `is_admin`. `open_mode: true` when the server runs without
   *  the token substrate (single shared LOOMCYCLE_AUTH_TOKEN). */
  async whoami(opts?: { signal?: AbortSignal }): Promise<WhoamiResponse> {
    return jsonFetch<WhoamiResponse>(this.ctx, "/v1/_me", opts);
  }

  // ---- v0.8.17/8.18 Pause / Resume / State ----

  /** Quiesce the runtime: new runs are refused and each in-flight run
   *  parks at its next iteration boundary, after the model or tool call it
   *  is in finishes — no tool call is cancelled. Waits up to `timeoutMs`
   *  (default 30 s, max 5 min) for runs to park; any that did not are named
   *  in `warnings`. Raises AlreadyPausingError on 409,
   *  PauseNotConfiguredError on 503. */
  async pauseRuntime(opts?: {
    timeoutMs?: number;
    signal?: AbortSignal;
  }): Promise<PauseResult> {
    const body =
      opts?.timeoutMs && opts.timeoutMs > 0
        ? { timeout_ms: opts.timeoutMs }
        : undefined;
    return postJSON<PauseResult>(this.ctx, "/v1/_pause", body, opts);
  }

  /** Release the runtime quiesce. Raises NotPausedError on 409. */
  async resumeRuntime(opts?: { signal?: AbortSignal }): Promise<ResumeResult> {
    return postJSON<ResumeResult>(this.ctx, "/v1/_resume", undefined, opts);
  }

  /** Current runtime state. Cheap query — atomic state + a
   *  bounded snapshots count. */
  async getRuntimeState(opts?: {
    signal?: AbortSignal;
  }): Promise<RuntimeStateResponse> {
    return jsonFetch<RuntimeStateResponse>(this.ctx, "/v1/_state", opts);
  }

  /** Trigger an immediate re-probe of every configured provider and
   *  return the refreshed availability matrix. Operator-only escape
   *  hatch when a transient outage stalls every provider and the
   *  runtime would otherwise 503 until the next periodic probe.
   *  Mirrors POST /v1/_resolve/probe. */
  async resolveProbe(opts?: {
    signal?: AbortSignal;
  }): Promise<ResolverMatrix> {
    return postJSON<ResolverMatrix>(
      this.ctx,
      "/v1/_resolve/probe",
      undefined,
      opts,
    );
  }

  /** The configured model aliases — the operator's top-level `models:` map,
   *  alias name → `{provider, model, kind?}` (`GET /v1/_models`). Non-secret and
   *  global (the same set for every tenant); tenant-readable. Store an alias on
   *  an agent or fork rather than the concrete model it names, and the agent
   *  follows when the operator retargets the alias. */
  async listModels(opts?: { signal?: AbortSignal }): Promise<ModelAliasesResponse> {
    return jsonFetch<ModelAliasesResponse>(this.ctx, "/v1/_models", opts);
  }

  /** For each user tier × tier, the ordered provider/model cascade a run
   *  resolves to now, top first, with live availability and the candidate
   *  `selected` (`GET /v1/_routing`). Tenant-readable. A non-admin caller gets
   *  `admin: false`, no raw `last_error`, and — when the operator-key gate
   *  restricts it — only the providers it can key itself
   *  (`operator_key_restricted: true`). */
  async getRouting(opts?: { signal?: AbortSignal }): Promise<RoutingResponse> {
    return jsonFetch<RoutingResponse>(this.ctx, "/v1/_routing", opts);
  }

  /** List the models a provider serves right now, by a live round-trip to it
   *  (`GET /v1/_providers/{id}/models`) rather than the cached probe matrix.
   *
   *  **Requires an admin token.** A `substrate:tenant` token is refused with a
   *  {@link LoomcycleError} whose `status` is 403 ("insufficient scope"); a
   *  model picker built on a tenant token should fall back to
   *  {@link LoomcycleClient.listModels} plus free-text model entry.
   *
   *  Errors carry the server's code on `e.code`: 404 `provider_unknown` (no such
   *  driver), 503 `provider_unavailable` (known, but not configured — e.g. no
   *  key), 502 `provider_list_failed` (the round-trip failed; bounded at 10 s
   *  server-side). */
  async listProviderModels(
    providerId: string,
    opts?: { signal?: AbortSignal },
  ): Promise<ProviderModelsResponse> {
    return jsonFetch<ProviderModelsResponse>(
      this.ctx,
      `/v1/_providers/${encodeURIComponent(providerId)}/models`,
      opts,
    );
  }

  // ---- Snapshot lifecycle ----

  /** Capture running-state into a per-section-semver JSON envelope.
   *  Raises SnapshotTooLargeError on 413 when the envelope exceeds
   *  the size cap (`maxBytes`; 512 MiB when unset or 0). */
  async createSnapshot(
    opts?: CreateSnapshotOptions & { signal?: AbortSignal },
  ): Promise<SnapshotCreateResponse> {
    const body: Record<string, unknown> = {};
    if (opts?.label) body.label = opts.label;
    if (opts?.includeHistory) body.include_history = true;
    if (opts?.includeHistorySince)
      body.include_history_since = opts.includeHistorySince;
    if (opts?.maxBytes && opts.maxBytes > 0) body.max_bytes = opts.maxBytes;
    return postJSON<SnapshotCreateResponse>(this.ctx, "/v1/_snapshots", body, opts);
  }

  /** List captured snapshots (most-recent first). Capped at 200
   *  server-side; the limit param defaults to 200 too. */
  async listSnapshots(opts?: {
    limit?: number;
    labelContains?: string;
    signal?: AbortSignal;
  }): Promise<SnapshotDescriptor[]> {
    const params = new URLSearchParams();
    if (opts?.limit && opts.limit > 0) params.set("limit", String(opts.limit));
    if (opts?.labelContains)
      params.set("label_contains", opts.labelContains);
    const qs = params.toString();
    const path = qs ? `/v1/_snapshots?${qs}` : "/v1/_snapshots";
    const resp = await jsonFetch<SnapshotListResponse>(this.ctx, path, opts);
    return resp.entries ?? [];
  }

  /** Fetch the full snapshot envelope including JSON content.
   *  Distinct from exportSnapshot (which is operator-facing
   *  "where did this land on the host" semantics with a download
   *  URL). Raises SnapshotNotFoundError on 404. */
  async getSnapshot(
    snapshotId: string,
    opts?: { signal?: AbortSignal },
  ): Promise<SnapshotEnvelope> {
    return jsonFetch<SnapshotEnvelope>(
      this.ctx,
      `/v1/_snapshots/${encodeURIComponent(snapshotId)}`,
      opts,
    );
  }

  /** Returns the URL of the snapshot's canonical envelope —
   *  synchronous and side-effect-free; does NOT issue an HTTP
   *  request. The endpoint is bearer-authed like every other
   *  `/v1/_snapshots/*` route, so callers must attach the same
   *  `Authorization: Bearer <token>` header when fetching this
   *  URL (e.g. `curl -H "Authorization: Bearer $TOKEN" ...`).
   *  There is no token query-param fallback. */
  exportSnapshotURL(snapshotId: string): string {
    this.refuseInWorkspace("exportSnapshotURL");
    return `${this.ctx.baseUrl}/v1/_snapshots/${encodeURIComponent(snapshotId)}/export`;
  }

  /** Open a client-tool host (RFC BC): a persistent WebSocket over which this
   *  client registers tools it runs on the user's machine + answers the
   *  agent's tool calls. Returns a started {@link ClientToolHost}; call
   *  `.close()` to stop. Uses the global WebSocket (browsers, Node 22+); pass
   *  `WebSocketImpl` (e.g. the `ws` package) on older Node. */
  connectClientTools(opts: ConnectClientToolsOptions): ClientToolHost {
    // A socket, not a fetch: the workspace shim never sees it.
    this.refuseInWorkspace("connectClientTools");
    // With a credential, every (re)connect mints a fresh one-time ticket (a
    // ticket is spent by the handshake); a host outliving one access token
    // mints the next through the provider. Without one (an open-mode
    // server) the socket is opened bare, as before.
    const auth =
      this.tokenProvider || this.ctx.authToken ? () => this.clientToolsCredential() : undefined;
    const host = new ClientToolHost(clientToolsURL(this.ctx.baseUrl), auth, opts);
    host.start();
    return host;
  }

  /** Mint a one-time ticket for the client-tool socket (RFC GJ): POST
   *  /v1/client-tools/ticket with this client's credential. The ticket opens
   *  one socket, within 30 s of the mint, as `ticket.<t>` in
   *  Sec-WebSocket-Protocol — the way a browser opens the socket under
   *  strict sign-in, where the bearer is not read from that header.
   *  connectClientTools calls it for you on every connect. */
  async clientToolsTicket(opts?: { signal?: AbortSignal }): Promise<{ ticket: string; expiresAt: string }> {
    const out = await postJSON<{ ticket: string; expires_at: string }>(
      this.ctx,
      "/v1/client-tools/ticket",
      undefined,
      opts,
    );
    return { ticket: out.ticket, expiresAt: out.expires_at };
  }

  /** The credential a client-tool connect presents: a fresh ticket, or —
   *  only when the server has no ticket route (an older runtime: 404/405)
   *  or issues no tickets (503 ticket_unavailable) and does not run strict
   *  sign-in — the bearer itself, as before. Under strict sign-in the
   *  bearer is never put in the handshake header: the server would not
   *  read it, and proxies and access logs do not treat that header as a
   *  credential. */
  private async clientToolsCredential(): Promise<ClientToolsCredential | undefined> {
    try {
      return { ticket: (await this.clientToolsTicket()).ticket };
    } catch (err) {
      const noTicket =
        err instanceof LoomcycleError &&
        (err.status === 404 || err.status === 405 || (err.status === 503 && err.code === "ticket_unavailable"));
      if (!noTicket) throw err;
      const me = await this.whoami();
      if (me.auth?.mode === "strict") {
        throw new LoomcycleError(
          "connectClientTools: this loomcycle runs strict sign-in and issues no client-tool ticket " +
            "(it needs a release with POST /v1/client-tools/ticket and LOOMCYCLE_SECRET_KEY set)",
          { code: "ticket_unavailable" },
        );
      }
      const token = this.tokenProvider ? await this.tokenProvider.getToken() : this.ctx.authToken;
      return token ? { bearer: token } : undefined;
    }
  }

  /** Restore from a same-instance snapshot id OR an inline
   *  envelope JSON. Idempotent: ON CONFLICT DO NOTHING per row;
   *  the returned counters reflect rows actually written.
   *  Raises SnapshotVersionError on 422 when a section's
   *  declared version is newer than the reader supports. */
  async restoreSnapshot(opts: {
    snapshotId?: string;
    /** Pass a parsed JSON object (e.g. `getSnapshot.json_content` or
     *  the result of JSON.parse on an exported envelope). */
    json?: unknown;
    includeHistory?: boolean;
    signal?: AbortSignal;
  }): Promise<SnapshotRestoreResponse> {
    if (!opts.snapshotId && opts.json === undefined) {
      // Client-side validation — match Python adapter's
      // InvalidArgumentError pattern but the typed-error layer
      // lives in errors.ts; for a thrown plain error here the
      // method's catchers just see the message.
      throw new Error(
        "restoreSnapshot: pass snapshotId or json (one is required)",
      );
    }
    if (opts.snapshotId && opts.json !== undefined) {
      throw new Error(
        "restoreSnapshot: pass only one of snapshotId or json",
      );
    }
    // When json is supplied the id path-segment is ignored
    // server-side; we use a placeholder "inline" segment to keep
    // the URL well-formed.
    const id = opts.snapshotId ?? "inline";
    const body: Record<string, unknown> = {};
    if (opts.includeHistory) body.include_history = true;
    if (opts.json !== undefined) body.json = opts.json;
    return postJSON<SnapshotRestoreResponse>(
      this.ctx,
      `/v1/_snapshots/${encodeURIComponent(id)}/restore`,
      body,
      opts,
    );
  }

  /** Delete a snapshot. Idempotent — succeeds whether or not the
   *  row existed (server returns 204 in both cases). */
  async deleteSnapshot(
    snapshotId: string,
    opts?: { signal?: AbortSignal },
  ): Promise<void> {
    await deleteRequest(
      this.ctx,
      `/v1/_snapshots/${encodeURIComponent(snapshotId)}`,
      opts,
    );
  }

  // ---- Memory admin ----

  /** memoryFocusQuery renders the super-admin tenant focus for the memory
   *  browse routes.
   *
   *  Only a super-admin's focus widens; the server IGNORES the value for a
   *  tenant-scoped principal rather than honouring-then-checking it, so sending
   *  it is always safe and never escalates. Omitting it resolves to the
   *  caller's own tenant, which is what every call did before this existed. */
  private static memoryFocusQuery(tenant?: string): URLSearchParams {
    const params = new URLSearchParams();
    if (tenant && tenant.trim() !== "") params.set("tenant", tenant.trim());
    return params;
  }

  /** List the kinds of memory scopes the server knows about
   *  (agent, user — or whatever the operator yaml declares). */
  async listMemoryScopes(opts?: {
    signal?: AbortSignal;
  }): Promise<MemoryScopesResponse> {
    return jsonFetch<MemoryScopesResponse>(this.ctx, "/v1/_memory/scopes", opts);
  }

  /** List the scope_ids that have at least one memory row under
   *  a given scope. */
  async listMemoryScopeIDs(
    scope: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<MemoryScopeIDsResponse> {
    const qs = LoomcycleClient.memoryFocusQuery(opts?.tenant).toString();
    return jsonFetch<MemoryScopeIDsResponse>(
      this.ctx,
      `/v1/_memory/scopes/${encodeURIComponent(scope)}${qs ? "?" + qs : ""}`,
      opts,
    );
  }

  /** List memory entries under a (scope, scope_id) tuple.
   *  Optional prefix narrows by key prefix. */
  async listMemoryEntries(
    scope: string,
    scopeID: string,
    opts?: {
      prefix?: string;
      limit?: number;
      /** Return only keys after this one, in key order: pass a page's
       *  `next_after` to read on, or a key past a group to skip it. */
      after?: string;
      tenant?: string;
      signal?: AbortSignal;
    },
  ): Promise<MemoryEntriesResponse> {
    const params = LoomcycleClient.memoryFocusQuery(opts?.tenant);
    if (opts?.prefix) params.set("prefix", opts.prefix);
    // Guard against `limit: 0` (falsy but valid-looking) and negatives —
    // both would either send `limit=0` (server treats as default but the
    // semantic is unclear) or `limit=-N` (server rejects). Only send the
    // param when the caller passed a meaningful positive number.
    if (opts?.limit && opts.limit > 0) params.set("limit", String(opts.limit));
    if (opts?.after) params.set("after", opts.after);
    const qs = params.toString();
    const path = `/v1/_memory/scopes/${encodeURIComponent(scope)}/${encodeURIComponent(scopeID)}/keys${qs ? "?" + qs : ""}`;
    return jsonFetch<MemoryEntriesResponse>(this.ctx, path, opts);
  }

  /** Read a single memory entry by (scope, scope_id, key). */
  async getMemoryEntry(
    scope: string,
    scopeID: string,
    key: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<MemoryEntryResponse> {
    const qs = LoomcycleClient.memoryFocusQuery(opts?.tenant).toString();
    return jsonFetch<MemoryEntryResponse>(
      this.ctx,
      `/v1/_memory/scopes/${encodeURIComponent(scope)}/${encodeURIComponent(scopeID)}/keys/${encodeURIComponent(key)}${qs ? "?" + qs : ""}`,
      opts,
    );
  }

  /** Read a key's one previous value — what its last set or delete replaced —
   *  without restoring it (RFC HW). 404 `no_previous` when it has none. */
  async getPreviousMemoryEntry(
    scope: string,
    scopeID: string,
    key: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<MemoryPreviousResponse> {
    const q = LoomcycleClient.memoryFocusQuery(opts?.tenant);
    q.set("previous", "true");
    return jsonFetch<MemoryPreviousResponse>(
      this.ctx,
      `/v1/_memory/scopes/${encodeURIComponent(scope)}/${encodeURIComponent(scopeID)}/keys/${encodeURIComponent(key)}?${q.toString()}`,
      opts,
    );
  }

  /** Swap a key's previous value back in (RFC HW): it becomes the entry again,
   *  and the value it replaces becomes the previous one, so a restore can be
   *  undone. A write, held to the rules of setMemoryEntry; 404 `no_previous`
   *  when there is nothing to restore. Answers an acknowledgement, without the
   *  value, as setMemoryEntry does. */
  async restoreMemoryEntry(
    scope: string,
    scopeID: string,
    key: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<MemoryRestoreResponse> {
    const qs = LoomcycleClient.memoryFocusQuery(opts?.tenant).toString();
    return postJSON<MemoryRestoreResponse>(
      this.ctx,
      `/v1/_memory/scopes/${encodeURIComponent(scope)}/${encodeURIComponent(scopeID)}/restore/${encodeURIComponent(key)}${qs ? "?" + qs : ""}`,
      {},
      { signal: opts?.signal },
    );
  }

  // ---- RFC BV memory-view: off-run search + embed-admin reads ----

  /** Off-run unified semantic search over one scope's memory
   *  (POST /v1/_memory/search). Spans BOTH plain k/v entries AND
   *  document-chunk bodies in one ranked list — each hit is tagged
   *  `kind: "memory" | "document"`, and a document hit carries
   *  `chunk_id` so the caller can fetch its entity block via
   *  document({ op: "get_chunk" }). The in-band Memory tool's `search`
   *  op is prefix-scoped + run-bound; this is its off-run twin for the
   *  admin/operator surface. HTTP-only (no gRPC RPC). `rank` / `dedup`
   *  are opaque ranking-config objects passed through as-is. */
  async memorySearch(
    input: MemorySearchInput,
    opts?: { signal?: AbortSignal },
  ): Promise<MemorySearchResponse> {
    const body: Record<string, unknown> = {
      query: input.query,
      scope: input.scope,
      scope_id: input.scopeId,
    };
    // Only send top_k when set — the server defaults + caps it (1..50).
    if (input.topK !== undefined) body.top_k = input.topK;
    if (input.rank !== undefined) body.rank = input.rank;
    if (input.dedup !== undefined) body.dedup = input.dedup;
    // Sent only when set, so an omitted selector keeps the endpoint's
    // span-everything default rather than encoding one here (RFC BW).
    if (input.sources !== undefined) body.sources = input.sources;
    // Sent only when set: an absent predicate leaves the search untouched, and
    // the server rejects a malformed one rather than silently ignoring it.
    if (input.when !== undefined) body.when = input.when;
    // The document filters: sent only when set, so a filter-free search's
    // response stays byte-identical (no `filter` echo).
    if (input.underPaths !== undefined) body.under_paths = input.underPaths;
    if (input.excludeUnderPaths !== undefined) body.exclude_under_paths = input.excludeUnderPaths;
    if (input.documentIds !== undefined) body.document_ids = input.documentIds;
    if (input.excludeDocumentIds !== undefined) body.exclude_document_ids = input.excludeDocumentIds;
    // The second scope's documents: sent only when set, so a one-scope search's
    // response stays byte-identical (no per-entry `scope`).
    if (input.documentsScope !== undefined) body.documents_scope = input.documentsScope;
    if (input.documentsScopeId !== undefined) body.documents_scope_id = input.documentsScopeId;
    return postJSON<MemorySearchResponse>(this.ctx, "/v1/_memory/search", body, {
      signal: opts?.signal,
    });
  }

  /** Per-(provider, model, dimension) row counts + total embedding
   *  bytes for one scope (GET /v1/_memory/embed_stats). The memory-view
   *  console shows this to spot a multi-embedder scope BEFORE a reembed
   *  migration. */
  async memoryEmbedStats(
    scope: string,
    opts?: { signal?: AbortSignal },
  ): Promise<MemoryEmbedStatsResponse> {
    return jsonFetch<MemoryEmbedStatsResponse>(
      this.ctx,
      `/v1/_memory/embed_stats?scope=${encodeURIComponent(scope)}`,
      opts,
    );
  }

  /** Re-embed a scope's rows whose stored embedder differs from the
   *  configured one (POST /v1/_memory/reembed). `dry_run` defaults TRUE
   *  server-side, so an omitted `dryRun` returns the planned migration
   *  WITHOUT writing; pass `dryRun: false` to commit. `limit` caps the
   *  rows processed per call (server default 1000). The response is a
   *  discriminated union on `dry_run` — narrow before reading its
   *  arm-specific fields. */
  // backfillEmbeddings embeds rows that carry none — what an embedder added AFTER the
  // rows were written leaves behind.
  //
  // dry_run defaults TRUE server-side and this only ever sends `false` to commit, the
  // same posture as reembedMemory: an omitted flag cannot accidentally spend thousands
  // of embedder calls.
  async backfillEmbeddings(
    scope: string,
    scopeId: string,
    opts?: { dryRun?: boolean; limit?: number; prefix?: string; tenant?: string; signal?: AbortSignal },
  ): Promise<MemoryBackfillResponse> {
    const query: Record<string, string> = { scope, scope_id: scopeId };
    if (opts?.dryRun === false) query.dry_run = "false";
    if (opts?.limit !== undefined && opts.limit > 0) query.limit = String(opts.limit);
    if (opts?.prefix) query.prefix = opts.prefix;
    // An ADMIN token must name the tenant: memory rows are keyed on it, so omitting it
    // silently targets the default tenant and reports a truthful-looking zero.
    if (opts?.tenant !== undefined) query.tenant = opts.tenant;
    return postJSON<MemoryBackfillResponse>(
      this.ctx,
      "/v1/_memory/backfill_embeddings",
      undefined,
      { query, signal: opts?.signal },
    );
  }

  // purgeStaleEmbeddings drops embeddings from rows that have no indexable text.
  //
  // THIS ONE DELETES, so the dry-run default matters more than on its siblings — and a
  // zero `stale` with `truncated: true` means the scan was cut short, not that the scope
  // is clean.
  async purgeStaleEmbeddings(
    scope: string,
    scopeId: string,
    opts?: { dryRun?: boolean; limit?: number; prefix?: string; tenant?: string; signal?: AbortSignal },
  ): Promise<MemoryPurgeResponse> {
    const query: Record<string, string> = { scope, scope_id: scopeId };
    if (opts?.dryRun === false) query.dry_run = "false";
    if (opts?.limit !== undefined && opts.limit > 0) query.limit = String(opts.limit);
    if (opts?.prefix) query.prefix = opts.prefix;
    if (opts?.tenant !== undefined) query.tenant = opts.tenant;
    return postJSON<MemoryPurgeResponse>(
      this.ctx,
      "/v1/_memory/purge_stale_embeddings",
      undefined,
      { query, signal: opts?.signal },
    );
  }

  async reembedMemory(
    scope: string,
    scopeId: string,
    opts?: { dryRun?: boolean; limit?: number; signal?: AbortSignal },
  ): Promise<MemoryReembedResponse> {
    const query: Record<string, string> = { scope, scope_id: scopeId };
    // Only send dry_run=false to commit; an omitted flag leaves the
    // server-side default (true) so a caller can't accidentally reembed.
    if (opts?.dryRun === false) query.dry_run = "false";
    if (opts?.limit !== undefined && opts.limit > 0) {
      query.limit = String(opts.limit);
    }
    return postJSON<MemoryReembedResponse>(
      this.ctx,
      "/v1/_memory/reembed",
      undefined,
      { query, signal: opts?.signal },
    );
  }

  // ---- Interruption ----

  /** List interrupts addressable to a user_id. Default filter is
   *  status=pending. */
  async listUserInterrupts(
    userId: string,
    opts?: { status?: InterruptStatus; signal?: AbortSignal },
  ): Promise<InterruptListResponse> {
    const status = opts?.status ?? "pending";
    return jsonFetch<InterruptListResponse>(
      this.ctx,
      `/v1/users/${encodeURIComponent(userId)}/interrupts?status=${encodeURIComponent(status)}`,
      opts,
    );
  }

  /** List interrupts emitted by a specific run. */
  async listRunInterrupts(
    runId: string,
    opts?: { status?: InterruptStatus; signal?: AbortSignal },
  ): Promise<InterruptListResponse> {
    const status = opts?.status ?? "pending";
    return jsonFetch<InterruptListResponse>(
      this.ctx,
      `/v1/runs/${encodeURIComponent(runId)}/interrupts?status=${encodeURIComponent(status)}`,
      opts,
    );
  }

  /** Resolve a pending Interruption.ask from outside the agent
   *  loop. Lets a TS-side dashboard or service act as the human
   *  answerer when operator yaml configures the consumer-MCP
   *  backend. Pass `disposition: "declined"` (or use
   *  {@link LoomcycleClient.cancelInterrupt}) to decline WITHOUT an
   *  answer so the waiting Question tool proceeds (RFC BH). A team walk's
   *  pause takes `action` instead of `answer`. */
  async resolveInterrupt(
    runId: string,
    interruptId: string,
    opts: ResolveInterruptOptions & { signal?: AbortSignal },
  ): Promise<unknown> {
    const body: Record<string, unknown> = {
      kind: opts.kind ?? "question",
      resolved_by: opts.resolvedBy ?? "client",
    };
    // A decline carries no answer; omit it rather than sending "" so the
    // server's "declined must not carry an answer" gate isn't tripped.
    if (opts.answer !== undefined) body.answer = opts.answer;
    if (opts.disposition !== undefined) body.disposition = opts.disposition;
    if (opts.action !== undefined) body.action = opts.action;
    if (opts.count !== undefined) body.count = opts.count;
    if (opts.state !== undefined) body.state = opts.state;
    return postJSON<unknown>(
      this.ctx,
      `/v1/runs/${encodeURIComponent(runId)}/interrupts/${encodeURIComponent(interruptId)}/resolve`,
      body,
      opts,
    );
  }

  /** Decline a pending Interruption.ask WITHOUT answering it (RFC BH) — the
   *  waiting Question tool returns a non-error "declined" result so the agent
   *  proceeds, and the run keeps going. A thin wrapper over
   *  {@link LoomcycleClient.resolveInterrupt} with `disposition: "declined"`
   *  (no answer). Mirrors POST .../resolve `{ disposition: "declined" }`. */
  async cancelInterrupt(
    runId: string,
    interruptId: string,
    opts?: { resolvedBy?: string; signal?: AbortSignal },
  ): Promise<unknown> {
    return this.resolveInterrupt(runId, interruptId, {
      disposition: "declined",
      resolvedBy: opts?.resolvedBy,
      signal: opts?.signal,
    });
  }

  // ---- v0.8.22 substrate admin (AgentDef + SkillDef) ----

  /** Invoke the AgentDef substrate tool over HTTP. Mirrors the
   *  MCP `agentdef` meta-tool and the in-band agent tool_use of
   *  the same name — different transport, identical semantics.
   *
   *  The `input.op` field discriminates create / fork / get /
   *  list / promote / retire. The remaining fields are op-specific;
   *  see the in-process tool's documentation.
   *
   *  Raises {@link SubstrateToolRefusedError} when the tool itself
   *  refuses the call (scope deny, empty body, allowed-tools
   *  widening, etc.) — distinct from transport failures so callers
   *  can branch on the typed error class.
   *
   *  Raises {@link InvalidArgumentError} on 400 (malformed JSON
   *  body); {@link AuthError} on 401; {@link UnavailableError} on
   *  503 (store / connector unwired). */
  async agentDef(
    input: SubstrateToolInput,
    opts?: { signal?: AbortSignal },
  ): Promise<SubstrateToolResponse> {
    return postJSON<SubstrateToolResponse>(this.ctx, "/v1/_agentdef", input, opts);
  }

  /** Register (or refresh) a code-js agent idempotently from an INLINE JS body
   *  — the typed "ship a code agent with no host filesystem" convenience
   *  (RFC J), mirror of {@link LoomcycleClient.ensureMcpServer}.
   *
   *  Runs `agentDef({op:"create", overlay:{provider:"code-js", code_body, …}})`,
   *  which is content-addressed-idempotent in loomcycle: a byte-identical
   *  re-registration is a no-op (`changed:false`), not a new version. This is
   *  what makes code agents work across container boundaries / pure-cloud —
   *  the JS no longer has to exist at `agent_code/<name>/index.js` on the
   *  sidecar's disk.
   *
   *  A body that does not compile, or is over the size cap, is refused
   *  (raises {@link SubstrateToolRefusedError}). Keep `${run.*}` /
   *  `${LOOMCYCLE_*}` placeholders in the body LITERAL so the content stays
   *  stable and dedup engages on re-register. */
  async ensureCodeAgent(
    opts: EnsureCodeAgentOptions,
    callOpts?: { signal?: AbortSignal },
  ): Promise<EnsureCodeAgentResult> {
    const overlay: AgentDefOverlay = { provider: "code-js", code_body: opts.code };
    if (opts.tools) overlay.tools = opts.tools;
    if (opts.tier) overlay.tier = opts.tier;
    if (opts.model) overlay.model = opts.model;
    const input: SubstrateToolInput = { op: "create", name: opts.name, overlay };
    if (opts.description) input.description = opts.description;

    const row = (await this.agentDef(input, callOpts)) as AgentDefRowResponse;
    return {
      name: opts.name,
      defId: row.def_id,
      version: row.version,
      changed: row.deduplicated !== true,
    };
  }

  /** Invoke the SkillDef substrate tool over HTTP. Mirror of
   *  {@link LoomcycleClient.agentDef} for skills (v0.8.22+). Same
   *  input grammar, same error class on refusal. See the
   *  agentDef() doc for the full shape and error contract. */
  async skillDef(
    input: SubstrateToolInput,
    opts?: { signal?: AbortSignal },
  ): Promise<SubstrateToolResponse> {
    return postJSON<SubstrateToolResponse>(this.ctx, "/v1/_skilldef", input, opts);
  }

  /** Invoke the v0.9.x MCPServerDef substrate tool over HTTP.
   *  Dynamic MCP server registration — register an HTTP /
   *  Streamable-HTTP MCP server at runtime so its tools become
   *  callable from any agent's `tools` list without a yaml
   *  edit + restart.
   *
   *  Operator-admin-only: this endpoint requires the bearer token.
   *
   *  Op-discriminated input: `{op: "create" | "fork" | "get" | "list"
   *  | "promote" | "retire" | "rediscover" | "verify", ...}`. Returns
   *  shape varies — narrow with {@link MCPServerDefRowResponse} for
   *  create/fork/get/list rows, {@link MCPServerDefVerifyResult} for
   *  verify responses.
   *
   *  Hard constraints (substrate refuses these):
   *  - Transport must be `http` or `streamable-http` (stdio stays
   *    yaml-only — dynamic registration doesn't allow process spawn).
   *  - URL hostname must be in LOOMCYCLE_HTTP_HOST_ALLOWLIST or (since
   *    v0.17.x) LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST — the latter is where
   *    a self-hosted loopback callback like `http://localhost:3000/api/mcp`
   *    belongs (SSRF defence at the registration boundary).
   *  - Name colliding with a static cfg.MCPServers entry is refused
   *    (yaml is ground truth; use a different name).
   *
   *  Raises {@link SubstrateToolRefusedError} on tool-level refusals
   *  (transport/host/yaml-name); {@link InvalidArgumentError} on 400
   *  (malformed JSON); {@link AuthError} on 401. */
  async mcpServerDef(
    input: SubstrateToolInput,
    opts?: { signal?: AbortSignal },
  ): Promise<SubstrateToolResponse> {
    return postJSON<SubstrateToolResponse>(this.ctx, "/v1/_mcpserverdef", input, opts);
  }

  /** Typed `MCPServerDef verify` — "is `contentSha256` the active version's
   *  hash for `name`?" `matches: true` is the no-op signal (the analog of
   *  the agent/skill verify-before-create dedup). Thin typed wrapper over
   *  {@link mcpServerDef}. */
  async mcpServerDefVerify(
    name: string,
    contentSha256: string,
    opts?: { signal?: AbortSignal },
  ): Promise<MCPServerDefVerifyResult> {
    return (await this.mcpServerDef(
      { op: "verify", name, content_sha256: contentSha256 },
      opts,
    )) as MCPServerDefVerifyResult;
  }

  /** Register (or refresh) a dynamic MCP server idempotently — the typed
   *  "register-if-changed" convenience for a consumer that re-registers its
   *  own callback server on every startup.
   *
   *  Runs `create`, which is content-addressed-idempotent (a byte-identical
   *  re-registration is a no-op, not a new version) AND auto-discovers the
   *  upstream's tools at ingestion — so {@link EnsureMcpServerResult.changed}
   *  is false on a stable-content re-register, and
   *  {@link EnsureMcpServerResult.discoveredToolCount} is populated straight
   *  from the `create` (no separate rediscover needed for the count). On a
   *  deduplicated re-register the count is absent (the tool surface was
   *  unchanged), so it reflects only the freshly-discovered case.
   *
   *  Pass {@link EnsureMcpServerOptions.rediscover} only to FORCE a refresh
   *  when the upstream's tools changed but the registration content didn't.
   *
   *  Keep `${run.*}` / `${LOOMCYCLE_*}` header placeholders LITERAL (don't
   *  resolve a per-restart token) or the content varies each boot and dedup
   *  can't engage. */
  async ensureMcpServer(
    opts: EnsureMcpServerOptions,
    callOpts?: { signal?: AbortSignal },
  ): Promise<EnsureMcpServerResult> {
    const overlay: Record<string, unknown> = {
      transport: opts.transport ?? "http",
      url: opts.url,
    };
    if (opts.headers) overlay.headers = opts.headers;
    if (opts.binaryResults) overlay.binary_results = opts.binaryResults;
    if (opts.binaryResultsMinBytes !== undefined) overlay.binary_results_min_bytes = opts.binaryResultsMinBytes;
    if (opts.discovery) overlay.discovery = opts.discovery;
    if (opts.callTimeoutSeconds !== undefined) overlay.call_timeout_seconds = opts.callTimeoutSeconds;
    if (opts.imageResults) overlay.image_results = opts.imageResults;
    const createInput: SubstrateToolInput = { op: "create", name: opts.name, overlay };
    if (opts.description) createInput.description = opts.description;

    const created = (await this.mcpServerDef(createInput, callOpts)) as MCPServerDefRowResponse;
    let row = created;
    let changed = created.deduplicated !== true;
    // create auto-discovers at ingestion → the count is on the create response.
    let discoveredToolCount = created.discovered;
    let discovery = created.discovery;

    if (opts.rediscover) {
      const red = (await this.mcpServerDef(
        { op: "rediscover", name: opts.name },
        callOpts,
      )) as MCPServerDefRowResponse;
      row = red;
      if (red.deduplicated !== true) changed = true;
      if (red.discovered !== undefined) discoveredToolCount = red.discovered;
      discovery = { status: "ok" }; // it throws when it cannot list them
    }

    const result: EnsureMcpServerResult = {
      name: opts.name,
      defId: row.def_id,
      version: row.version,
      changed,
    };
    if (discoveredToolCount !== undefined) result.discoveredToolCount = discoveredToolCount;
    if (discovery !== undefined) result.discovery = discovery;
    return result;
  }

  /** Invoke the v1.x RFC E ScheduleDef substrate tool over HTTP.
   *  Author + fork + retire scheduled-run definitions at runtime.
   *  Mirror of {@link LoomcycleClient.agentDef} for schedules — the
   *  primary use case is JobEmber-style "fork a yaml template
   *  per-user with their bearer + tier cron" workflows.
   *
   *  Operator-admin-only: this endpoint requires the bearer token.
   *
   *  Op-discriminated input: `{op: "create" | "fork" | "get" |
   *  "list" | "retire", ...}`. Note that ScheduleDef has 5 ops
   *  (no separate `promote` — forks auto-promote by default per
   *  RFC E's worked example; no `verify` — no content_sha256 in
   *  v1.x).
   *
   *  Sharp edges (substrate refuses these):
   *  - Name colliding with a static cfg.ScheduledRuns entry is
   *    refused on `create` (yaml is ground truth; use `fork` to
   *    derive a new version).
   *  - Fork against a template with `required_credentials` must
   *    supply all keys in `user_credentials` — loud-fail at fork
   *    time rather than silent ingestion-time failure when the
   *    sweeper fires.
   *  - Cron syntax is validated server-side; invalid expressions
   *    refuse with a parse error.
   *
   *  Raises {@link SubstrateToolRefusedError} on tool-level refusals
   *  (static-name collision, missing required credential, invalid
   *  cron, etc.); {@link InvalidArgumentError} on 400 (malformed
   *  JSON); {@link AuthError} on 401.
   *
   *  Annotate the input as {@link ScheduleDefInput} to have the overlay and
   *  each op's fields checked (including `add_hook` / `remove_hook`, which the
   *  loose {@link SubstrateToolInput} does not list); a loose input is sent
   *  as it is. For create / fork, {@link LoomcycleClient.createScheduleDef} /
   *  {@link LoomcycleClient.forkScheduleDef} check a bare literal too. */
  async scheduleDef(
    input: ScheduleDefInput | SubstrateToolInput,
    opts?: { signal?: AbortSignal },
  ): Promise<SubstrateToolResponse> {
    return postJSON<SubstrateToolResponse>(this.ctx, "/v1/_scheduledef", input, opts);
  }

  /** `scheduleDef({op: "create"})` with the overlay typed and no loose
   *  fallback. {@link ScheduleDefOverlay} stays OPEN (the server drops keys it
   *  does not know), so a misspelt key still compiles here; what fails is a
   *  wrong type or value on a key it declares (`concurrency_policy: "skip"`,
   *  an `on_complete` entry missing its `tool`). New versions are promoted
   *  unless `promote: false`. */
  async createScheduleDef(
    name: string,
    overlay: ScheduleDefOverlay,
    opts?: CreateDefOptions,
  ): Promise<ScheduleDefRowResponse> {
    return (await this.scheduleDef(
      defWriteInput("create", name, overlay, opts),
      signalOpts(opts),
    )) as ScheduleDefRowResponse;
  }

  /** `scheduleDef({op: "fork"})`, typed like
   *  {@link LoomcycleClient.createScheduleDef}. A field the overlay leaves out
   *  keeps the parent's; the credential maps merge key by key. Forks the
   *  active version of `name` (or its yaml template) unless `parentDefId` is
   *  given; promoted unless `promote: false`. */
  async forkScheduleDef(
    name: string,
    overlay: ScheduleDefOverlay,
    opts?: ForkDefOptions,
  ): Promise<ScheduleDefRowResponse> {
    return (await this.scheduleDef(
      defWriteInput("fork", name, overlay, opts),
      signalOpts(opts),
    )) as ScheduleDefRowResponse;
  }

  /** Invoke the v1.x RFC G A2AServerCardDef substrate tool over HTTP.
   *  Author + fork + retire A2A server-card definitions at runtime.
   *  Mirror of {@link LoomcycleClient.scheduleDef} for A2A server cards.
   *
   *  Operator-admin-only: this endpoint requires the bearer token.
   *
   *  Op-discriminated input: `{op: "create" | "fork" | "get" |
   *  "list" | "retire", ...}`.
   *
   *  Raises {@link SubstrateToolRefusedError} on tool-level refusals;
   *  {@link InvalidArgumentError} on 400 (malformed JSON);
   *  {@link AuthError} on 401. */
  async a2aServerCardDef(
    input: SubstrateToolInput,
    opts?: { signal?: AbortSignal },
  ): Promise<SubstrateToolResponse> {
    return postJSON<SubstrateToolResponse>(this.ctx, "/v1/_a2aservercarddef", input, opts);
  }

  /** Invoke the v1.x RFC G A2AAgentDef substrate tool over HTTP.
   *  Author + fork + retire A2A agent definitions at runtime.
   *  Mirror of {@link LoomcycleClient.scheduleDef} for A2A agents.
   *
   *  Operator-admin-only: this endpoint requires the bearer token.
   *
   *  Op-discriminated input: `{op: "create" | "fork" | "get" |
   *  "list" | "retire", ...}`.
   *
   *  Raises {@link SubstrateToolRefusedError} on tool-level refusals;
   *  {@link InvalidArgumentError} on 400 (malformed JSON);
   *  {@link AuthError} on 401. */
  async a2aAgentDef(
    input: SubstrateToolInput,
    opts?: { signal?: AbortSignal },
  ): Promise<SubstrateToolResponse> {
    return postJSON<SubstrateToolResponse>(this.ctx, "/v1/_a2aagentdef", input, opts);
  }

  /** Invoke the v1.x RFC H WebhookDef substrate tool over HTTP.
   *  Author + fork + retire inbound webhook definitions at runtime.
   *  Mirror of {@link LoomcycleClient.a2aAgentDef} for inbound webhooks.
   *
   *  Operator-admin-only: this endpoint requires the bearer token.
   *
   *  Op-discriminated input: `{op: "create" | "fork" | "get" |
   *  "list" | "retire", ...}`.
   *
   *  Raises {@link SubstrateToolRefusedError} on tool-level refusals;
   *  {@link InvalidArgumentError} on 400 (malformed JSON);
   *  {@link AuthError} on 401.
   *
   *  Annotate the input as {@link WebhookDefInput} to have the overlay and
   *  each op's fields checked; a loose input is sent as it is. For create /
   *  fork, {@link LoomcycleClient.createWebhookDef} /
   *  {@link LoomcycleClient.forkWebhookDef} check a bare literal too. */
  async webhookDef(
    input: WebhookDefInput | SubstrateToolInput,
    opts?: { signal?: AbortSignal },
  ): Promise<SubstrateToolResponse> {
    return postJSON<SubstrateToolResponse>(this.ctx, "/v1/_webhookdef", input, opts);
  }

  /** `webhookDef({op: "create"})` with the overlay typed and no loose
   *  fallback. {@link WebhookDefOverlay} stays OPEN for now (the server drops
   *  keys it does not know), so a misspelt key still compiles here; what
   *  fails is a wrong type or value on a key it declares (`delivery: "run"`,
   *  `auth.kind: "basic"`, a misspelt key inside `rate_limit`). Promoted
   *  unless `promote: false`. */
  async createWebhookDef(
    name: string,
    overlay: WebhookDefOverlay,
    opts?: CreateDefOptions,
  ): Promise<WebhookDefRowResponse> {
    return (await this.webhookDef(
      defWriteInput("create", name, overlay, opts),
      signalOpts(opts),
    )) as WebhookDefRowResponse;
  }

  /** `webhookDef({op: "fork"})`, typed like
   *  {@link LoomcycleClient.createWebhookDef}. A field the overlay leaves out
   *  keeps the parent's; naming exactly one of `agent` / `channel` / `team`
   *  clears the other two. Forks the active version of `name` (or its yaml
   *  template) unless `parentDefId` is given; promoted unless
   *  `promote: false`. */
  async forkWebhookDef(
    name: string,
    overlay: WebhookDefOverlay,
    opts?: ForkDefOptions,
  ): Promise<WebhookDefRowResponse> {
    return (await this.webhookDef(
      defWriteInput("fork", name, overlay, opts),
      signalOpts(opts),
    )) as WebhookDefRowResponse;
  }

  /** Invoke the RFC I MR-3a MemoryBackendDef substrate tool over HTTP.
   *  Author + fork + retire named memory backend definitions at runtime.
   *  Mirror of {@link LoomcycleClient.webhookDef} for memory backends.
   *
   *  Operator-admin-only: this endpoint requires the bearer token.
   *
   *  Op-discriminated input: `{op: "create" | "fork" | "get" |
   *  "list" | "retire", ...}`.
   *
   *  Raises {@link SubstrateToolRefusedError} on tool-level refusals;
   *  {@link InvalidArgumentError} on 400 (malformed JSON);
   *  {@link AuthError} on 401. */
  async memoryBackendDef(
    input: SubstrateToolInput,
    opts?: { signal?: AbortSignal },
  ): Promise<SubstrateToolResponse> {
    return postJSON<SubstrateToolResponse>(this.ctx, "/v1/_memorybackenddef", input, opts);
  }

  /** DocumentSourceDef substrate ops (create/fork/get/list/retire) — RFC CE
   *  remote-document-source registration. Operator-admin only. Authors + forks
   *  named peer document sources the Document tool's set_remote/sync consume.
   *  Static document_sources.<name>: yaml stays immutable ground truth; this
   *  produces the derived layer. Mirrors POST /v1/_documentsourcedef. */
  async documentSourceDef(
    input: SubstrateToolInput,
    opts?: { signal?: AbortSignal },
  ): Promise<SubstrateToolResponse> {
    return postJSON<SubstrateToolResponse>(this.ctx, "/v1/_documentsourcedef", input, opts);
  }

  /** HookDef substrate ops (create/fork/get/list/promote/retire/verify/delete)
   *  — reusable hook definitions: the event a hook answers, the tools it
   *  matches, its body (code-js or a webhook URL), fail mode and timeout.
   *  Tenant-confined like agentDef. A HookDef fires on nothing by itself; an
   *  agent definition, a team definition or a run names it. Mirrors
   *  POST /v1/_hookdef.
   *
   *  Annotate the input as {@link HookDefInput} to have the overlay checked
   *  against the definition the server decodes STRICTLY — an unknown overlay
   *  key is then a compile error instead of a refusal. A loose
   *  {@link SubstrateToolInput} is sent as it is — including a bare literal
   *  with a misspelt key, which falls through to that loose shape. To have a
   *  bare literal checked, use {@link LoomcycleClient.createHookDef} /
   *  {@link LoomcycleClient.forkHookDef}. */
  async hookDef(
    input: HookDefInput | SubstrateToolInput,
    opts?: { signal?: AbortSignal },
  ): Promise<SubstrateToolResponse> {
    return postJSON<SubstrateToolResponse>(this.ctx, "/v1/_hookdef", input, opts);
  }

  /** `hookDef({op: "create"})` with no loose fallback: `overlay` is the
   *  CLOSED {@link HookDefOverlay}, so any key the server would refuse is a
   *  compile error, even in a bare literal. Every create mints a new version
   *  (use {@link LoomcycleClient.ensureHookDef} to register only on change);
   *  promoted unless `promote: false`. */
  async createHookDef(
    name: string,
    overlay: HookDefOverlay,
    opts?: CreateDefOptions,
  ): Promise<HookDefRowResponse> {
    return (await this.hookDef(
      defWriteInput("create", name, overlay, opts),
      signalOpts(opts),
    )) as HookDefRowResponse;
  }

  /** `hookDef({op: "fork"})`, closed like
   *  {@link LoomcycleClient.createHookDef}. Each top-level field given replaces
   *  the parent's; `null` clears one. Forks the active version of `name` in
   *  your tenant unless `parentDefId` is given. NOT promoted unless
   *  `promote: true` — authoring and putting in force are two steps. */
  async forkHookDef(
    name: string,
    overlay: HookDefForkOverlay,
    opts?: ForkDefOptions,
  ): Promise<HookDefRowResponse> {
    return (await this.hookDef(
      defWriteInput("fork", name, overlay, opts),
      signalOpts(opts),
    )) as HookDefRowResponse;
  }

  /** Register a HookDef idempotently — the register-on-every-boot
   *  convenience, sibling of {@link LoomcycleClient.ensureMcpServer}.
   *
   *  Unlike MCPServerDef and AgentDef, a HookDef `create` is NOT
   *  content-addressed: every create mints a new version. And the hash
   *  `verify` compares is computed over the server's own JSON encoding of the
   *  definition, which this client cannot reproduce byte for byte. So instead
   *  this reads the active version (`verify` for its def_id — it answers
   *  `deployed: false` rather than raising — then `get`) and compares its
   *  stored definition with `overlay`, both normalized the way the server
   *  normalizes (`fail_mode` defaults to `"open"`, an empty `match.tools`,
   *  description, header map or timeout is dropped). Equal → no write,
   *  `changed: false`. Otherwise `create` with the default promote, which
   *  makes the new version active.
   *
   *  The normalization only collapses what the server collapses, so a real
   *  change is never skipped; should the server come to normalize something
   *  more, the cost is a redundant version, not a lost one. The rationale
   *  in {@link EnsureHookDefOptions.description} is not part of the
   *  definition and does not count as a change. */
  async ensureHookDef(
    name: string,
    overlay: HookDefOverlay,
    opts?: EnsureHookDefOptions,
  ): Promise<EnsureHookDefResult> {
    const callOpts = signalOpts(opts);
    const verified = (await this.hookDef(
      { op: "verify", name },
      callOpts,
    )) as HookDefVerifyResult;
    if (verified.deployed && verified.current_def_id) {
      // By def_id, not name: the version verify reported, even if another
      // writer promotes a different one in between.
      const active = (await this.hookDef(
        { op: "get", def_id: verified.current_def_id },
        callOpts,
      )) as HookDefRowResponse;
      if (sameJSON(normalizeHookDef(active.definition), normalizeHookDef(overlay))) {
        return { name, defId: active.def_id, version: active.version, changed: false };
      }
    }
    const input: HookDefInput = { op: "create", name, overlay };
    if (opts?.description) input.description = opts.description;
    const row = (await this.hookDef(input, callOpts)) as HookDefRowResponse;
    return { name, defId: row.def_id, version: row.version, changed: true };
  }

  /** OperatorTokenDef substrate ops (create/rotate/retire/get/list) —
   *  RFC L OSS multi-tenant authorization. Operator-admin only. The
   *  token plaintext is returned ONCE in the create/rotate response.
   *  Mirrors POST /v1/_operatortokendef. */
  async operatorTokenDef(
    input: SubstrateToolInput,
    opts?: { signal?: AbortSignal },
  ): Promise<SubstrateToolResponse> {
    return postJSON<SubstrateToolResponse>(this.ctx, "/v1/_operatortokendef", input, opts);
  }

  // ---- RFC AH (v0.35.0) dynamic filesystem volumes ----

  /** Invoke the RFC AH VolumeDef substrate tool over HTTP. Provision +
   *  manage CONFINED, per-tenant filesystem volumes at runtime.
   *  Tenant-confined (ScopeTenant, not operator-admin-only): the runtime
   *  stamps the caller's authoritative tenant and opaque-404s cross-tenant.
   *
   *  Op-discriminated input. A VolumeDef is FLAT (a pointer to mutable
   *  on-disk state, not a versioned definition), so the op set is
   *  `{op: "create" | "get" | "list" | "delete" | "purge", ...}` — NOT the
   *  content-addressed retire/promote/fork of the other Def families:
   *  - `create` — `{op, name, mode}`. The runtime DERIVES the path inside the
   *    operator-blessed `dynamic_root` (`<root>/<tenant>/<name>`) and
   *    `MkdirAll`s it; you never supply a host path.
   *  - `delete` — non-destructive: drops the mapping, leaves files on disk.
   *  - `purge`  — destructive: drops the mapping AND `RemoveAll`s the tree.
   *
   *  Raises {@link SubstrateToolRefusedError} on tool-level refusals
   *  (collision with a static volume name, no `dynamic_root` configured,
   *  cross-tenant); {@link InvalidArgumentError} on 400; {@link AuthError}
   *  on 401. */
  async volumeDef(
    input: SubstrateToolInput,
    opts?: { signal?: AbortSignal },
  ): Promise<SubstrateToolResponse> {
    return postJSON<SubstrateToolResponse>(this.ctx, "/v1/_volumedef", input, opts);
  }

  // ---- Workspace egress routes (RFC GW P4) ----

  /** Invoke the EgressRouteDef tool over HTTP: the routes this tenant's
   *  workspaces may reach the network through (`http://egress/<name>/…` in a
   *  session). Tenant operators only (`substrate:tenant`); the runtime stamps
   *  the caller's tenant and opaque-404s another tenant's route. Off unless
   *  the operator sets `workspace.egress.tenant_routes`.
   *
   *  - `create` — `{op, name, url, methods?, credential?, auth?, header?}`.
   *    A credential must be a tenant credential whose `allowed_urls` cover
   *    `url`. A held name is refused: replace a route by delete, then create.
   *  - `get` / `list` — each route as an {@link EgressRouteView}, with
   *    `writes: true` when a method may change something upstream.
   *  - `delete` — `{op, name}`.
   *
   *  Raises {@link SubstrateToolRefusedError} on a refusal (tenant routes off,
   *  host not allowed, operator route name, credential not covering). */
  async egressRouteDef(
    input: EgressRouteDefInput,
    opts?: { signal?: AbortSignal },
  ): Promise<SubstrateToolResponse> {
    return postJSON<SubstrateToolResponse>(this.ctx, "/v1/_egressroutedef", input, opts);
  }

  // ---- Stored design systems (RFC HM Amendment 4) ----

  /** Invoke the DesignSystemDef tool over HTTP: this tenant's own FluidUI
   *  design systems, which every agent of the tenant may name as a surface's
   *  `design.system`. Tenant operators only (`substrate:tenant`); the runtime
   *  stamps the caller's tenant and reads another tenant's version as not
   *  found.
   *
   *  - `create` — `{op, name, design, description?, promote?}`; promoted by
   *    default. The design is held to the checks a built-in is, contrast
   *    included.
   *  - `fork` — `{op, name, parent_def_id?, design?, promote?}`; not promoted
   *    by default.
   *  - `get` — `{op, def_id}`, a {@link DesignSystemDefRecord} with its design.
   *  - `list` — `{op, name?}`: a design's versions, or every design name as
   *    {@link DesignSystemDefNameSummary}.
   *  - `retire` / `promote` — `{op, def_id, retired?}`.
   *  - `check` — `{op, design, name?}`: validate and resolve without storing.
   *
   *  Raises {@link SubstrateToolRefusedError} on a refusal (a built-in's name,
   *  a design under the contrast floor, a token out of range). */
  async designSystemDef(
    input: DesignSystemDefInput,
    opts?: { signal?: AbortSignal },
  ): Promise<SubstrateToolResponse> {
    return postJSON<SubstrateToolResponse>(this.ctx, "/v1/_designsystemdef", input, opts);
  }

  // ---- Tenant fonts (RFC HM Amendment 5) ----

  /** Invoke the FontDef tool over HTTP: this tenant's own WOFF2 fonts, for a
   *  FluidUI design to name beside the bundled families. Tenant operators
   *  only (`substrate:tenant`); no agent can call it. The runtime stamps the
   *  caller's tenant and reads another tenant's version or face hash as not
   *  found.
   *
   *  - `create` — `{op, name, family, license, faces, description?,
   *    promote?}`; each face `{weight, style, unicode_range?, data | sha256}`,
   *    `data` the WOFF2 file as standard base64. Promoted by default.
   *  - `fork` — `{op, name, parent_def_id?, family?, license?, faces?,
   *    promote?}`; defaults to the parent's, not promoted by default.
   *  - `get` — `{op, def_id}` or `{op, name}` (the active version), a
   *    {@link FontDefRecord}.
   *  - `list` — `{op, name?}`: a font's versions, or every font name as
   *    {@link FontDefNameSummary} with `used_bytes` and `limit_bytes`.
   *  - `retire` / `promote` — `{op, def_id, retired?}`.
   *  - `face` — `{op, sha256}`: one stored face file as base64.
   *
   *  WOFF2 only, at most 1 MiB a face, 8 faces a font and 32 MiB of font
   *  files a tenant; one request is bounded (8 MiB over HTTP), so a larger
   *  family is stored with fork, naming the stored faces by sha256. Raises
   *  {@link SubstrateToolRefusedError} on a refusal (not WOFF2, a malformed
   *  container, a bundled name, the tenant's quota). */
  async fontDef(input: FontDefInput, opts?: { signal?: AbortSignal }): Promise<SubstrateToolResponse> {
    return postJSON<SubstrateToolResponse>(this.ctx, "/v1/_fontdef", input, opts);
  }

  // ---- Outbound webhooks (RFC HX) ----

  /** Invoke the OutboundWebhookDef tool over HTTP: the outbound webhooks this
   *  tenant's agents may call (an agent's `webhooks` grant names them) and its
   *  channels may deliver to. Tenant operators only (`substrate:tenant`); the
   *  runtime stamps the caller's tenant and answers another tenant's version
   *  as not found. Versioned: a definition is owned at `level` `"tenant"`
   *  (default) or `"user"` (with `user_id`).
   *
   *  - `create` / `fork` — `definition` is the WHOLE definition, decoded
   *    strictly; a fork without one keeps the parent's. Promoted unless
   *    `promote: false`. A credential is a `"$cred:<name>"` reference to a
   *    tenant credential whose `allowed_urls` cover the URL.
   *  - `get` (`def_id`) / `list` (names, or one name's versions) /
   *    `promote` / `retire` / `delete` — by version.
   *  - `test` — sends one real request through a version and returns its
   *    response as an {@link OutboundWebhookTestResult}.
   *  - `deliveries` — one webhook's queued sends, newest first, as
   *    {@link OutboundWebhookDeliveriesResponse}; never a body.
   *
   *  Raises {@link SubstrateToolRefusedError} on a refusal (unknown key,
   *  host not allowed, credential not covering, name already defined). */
  async outboundWebhookDef(
    input: OutboundWebhookDefInput | SubstrateToolInput,
    opts?: { signal?: AbortSignal },
  ): Promise<SubstrateToolResponse> {
    return postJSON<SubstrateToolResponse>(this.ctx, "/v1/_outboundwebhookdef", input, opts);
  }

  /** `outboundWebhookDef({op: "create"})` with the CLOSED
   *  {@link OutboundWebhookDefinition}, so a key the server would refuse is a
   *  compile error even in a bare literal. Promoted unless `promote: false`. */
  async createOutboundWebhookDef(
    name: string,
    definition: OutboundWebhookDefinition,
    opts?: OutboundWebhookDefWriteOptions,
  ): Promise<OutboundWebhookDefRow> {
    return (await this.outboundWebhookDef(
      outboundWebhookWriteInput("create", name, definition, opts),
      signalOpts(opts),
    )) as OutboundWebhookDefRow;
  }

  /** `outboundWebhookDef({op: "fork"})`, closed like
   *  {@link LoomcycleClient.createOutboundWebhookDef}. `definition` replaces
   *  the parent's whole; omitted, the parent's is kept (a new version with a
   *  new `description`). Forks the active version of `name` unless
   *  `parentDefId` is given; promoted unless `promote: false`. */
  async forkOutboundWebhookDef(
    name: string,
    definition?: OutboundWebhookDefinition,
    opts?: OutboundWebhookDefWriteOptions,
  ): Promise<OutboundWebhookDefRow> {
    return (await this.outboundWebhookDef(
      outboundWebhookWriteInput("fork", name, definition, opts),
      signalOpts(opts),
    )) as OutboundWebhookDefRow;
  }

  // ---- App clients (RFC FL ClientDef) ----
  //
  // The apps that sign people in through this server's gates, registered at
  // runtime beside the config's `auth.clients`. A tenant operator
  // (substrate:tenant) registers its own tenant's; an admin any tenant's, or
  // one for every tenant. Config clients are read only here, and another
  // tenant's client answers as not found. A refusal raises
  // SubstrateToolRefusedError. Each method posts to `POST /v1/_clientdef`.

  /** The ClientDef op dispatch, as sent: `{op, name?, def_id?, client?,
   *  description?, tenant?, content_sha256?}`. The typed methods below are
   *  the usual way in. */
  async clientDef(input: ClientDefInput, opts?: { signal?: AbortSignal }): Promise<unknown> {
    return postJSON<unknown>(this.ctx, "/v1/_clientdef", input, opts);
  }

  /** Register an app (`op: "create"`). Its redirect URIs and origins are
   *  checked as strictly as a config client's. `tenant` is for an admin: the
   *  tenant whose people it signs in, "" (the default) for every tenant. */
  async createClientDef(
    name: string,
    client: AppClientConfig,
    opts?: { description?: string; tenant?: string; signal?: AbortSignal },
  ): Promise<ClientDefRecord> {
    const input: ClientDefInput = { op: "create", name, client };
    if (opts?.description !== undefined) input.description = opts.description;
    if (opts?.tenant !== undefined) input.tenant = opts.tenant;
    return (await this.clientDef(input, signalOpts(opts))) as ClientDefRecord;
  }

  /** Change an app (`op: "update"`): a new version, whole. Codes issued
   *  under the old version that were not exchanged yet stop working. */
  async updateClientDef(
    name: string,
    client: AppClientConfig,
    opts?: { description?: string; signal?: AbortSignal },
  ): Promise<ClientDefRecord> {
    const input: ClientDefInput = { op: "update", name, client };
    if (opts?.description !== undefined) input.description = opts.description;
    return (await this.clientDef(input, signalOpts(opts))) as ClientDefRecord;
  }

  /** One app by name (a config client too) or one version by `def_id`
   *  (`op: "get"`). */
  async getClientDef(
    ref: { name?: string; def_id?: string },
    opts?: { signal?: AbortSignal },
  ): Promise<AppClientEntry> {
    return (await this.clientDef({ op: "get", ...ref }, opts)) as AppClientEntry;
  }

  /** The apps the caller may see, config ones included (`op: "list"`). An
   *  admin may focus one tenant with `tenant` ("" = the every-tenant ones). */
  async listClientDefs(opts?: { tenant?: string; signal?: AbortSignal }): Promise<ClientDefListResponse> {
    const input: ClientDefInput = { op: "list" };
    if (opts?.tenant !== undefined) input.tenant = opts.tenant;
    return (await this.clientDef(input, signalOpts(opts))) as ClientDefListResponse;
  }

  /** Take an app out of service (`op: "retire"`): its unused codes are
   *  voided, its sign-ins revoked and their access tokens retired. The name
   *  is not reusable. */
  async retireClientDef(name: string, opts?: { signal?: AbortSignal }): Promise<ClientDefRetireResult> {
    return (await this.clientDef({ op: "retire", name }, opts)) as ClientDefRetireResult;
  }

  /** Give a confidential app a new client secret (`op: "rotate_secret"`),
   *  shown this once; the secrets it replaces keep working for `overlap`
   *  (default 24h, at most 30d, "0s" ends them at once). */
  async rotateClientDefSecret(
    name: string,
    opts?: { overlap?: string; signal?: AbortSignal },
  ): Promise<ClientDefSecretRotation> {
    const input: ClientDefInput = { op: "rotate_secret", name };
    if (opts?.overlap !== undefined) input.overlap = opts.overlap;
    return (await this.clientDef(input, signalOpts(opts))) as ClientDefSecretRotation;
  }

  /** Whether an app is deployed and, with `contentSha256`, whether it matches
   *  (`op: "verify"`). An absent app answers `deployed: false`. */
  async verifyClientDef(
    name: string,
    opts?: { contentSha256?: string; signal?: AbortSignal },
  ): Promise<ClientDefVerifyResult> {
    const input: ClientDefInput = { op: "verify", name };
    if (opts?.contentSha256) input.content_sha256 = opts.contentSha256;
    return (await this.clientDef(input, signalOpts(opts))) as ClientDefVerifyResult;
  }

  /** The apps the caller may see, by name (`GET /v1/_clientdef/names`). An
   *  admin may focus one tenant with `tenant`; unlike the other families'
   *  name lists, `""` is a focus too (the every-tenant apps). */
  async listClientDefNames(opts?: { tenant?: string; signal?: AbortSignal }): Promise<ClientDefNamesResponse> {
    const q = opts?.tenant !== undefined ? `?tenant=${encodeURIComponent(opts.tenant)}` : "";
    return jsonFetch<ClientDefNamesResponse>(this.ctx, `/v1/_clientdef/names${q}`, opts);
  }

  // ---- Def name enumeration (GET /v1/_<family>def/names) ----
  //
  // Every name declared in one substrate family, each with its version
  // roll-up — what the op-dispatched `list` op cannot give (it lists the
  // versions of ONE name). Tenant-scoped server-side: a substrate:tenant token
  // sees only its own tenant's names; an admin sees all, or focuses one tenant
  // with `tenant` (ignored for a tenant token). The TeamDef family is
  // {@link LoomcycleClient.listTeams}.

  private listDefNames<T>(
    family: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<T> {
    const q = opts?.tenant ? `?tenant=${encodeURIComponent(opts.tenant)}` : "";
    return jsonFetch<T>(this.ctx, `/v1/_${family}/names${q}`, opts);
  }

  /** Every AgentDef name (`GET /v1/_agentdef/names`). */
  async listAgentDefNames(opts?: { tenant?: string; signal?: AbortSignal }): Promise<DefNamesResponse> {
    return this.listDefNames<DefNamesResponse>("agentdef", opts);
  }

  /** Every SkillDef name (`GET /v1/_skilldef/names`). */
  async listSkillDefNames(opts?: { tenant?: string; signal?: AbortSignal }): Promise<DefNamesResponse> {
    return this.listDefNames<DefNamesResponse>("skilldef", opts);
  }

  /** Every HookDef name (`GET /v1/_hookdef/names`). */
  async listHookDefNames(opts?: { tenant?: string; signal?: AbortSignal }): Promise<DefNamesResponse> {
    return this.listDefNames<DefNamesResponse>("hookdef", opts);
  }

  /** Every MCPServerDef name (`GET /v1/_mcpserverdef/names`). */
  async listMcpServerDefNames(opts?: { tenant?: string; signal?: AbortSignal }): Promise<DefNamesResponse> {
    return this.listDefNames<DefNamesResponse>("mcpserverdef", opts);
  }

  /** Every ScheduleDef name (`GET /v1/_scheduledef/names`). Substrate only —
   *  {@link LoomcycleClient.listAllSchedules} merges in the static yaml ones. */
  async listScheduleDefNames(opts?: { tenant?: string; signal?: AbortSignal }): Promise<DefNamesResponse> {
    return this.listDefNames<DefNamesResponse>("scheduledef", opts);
  }

  /** Every A2AServerCardDef name (`GET /v1/_a2aservercarddef/names`). */
  async listA2AServerCardDefNames(opts?: { tenant?: string; signal?: AbortSignal }): Promise<DefNamesResponse> {
    return this.listDefNames<DefNamesResponse>("a2aservercarddef", opts);
  }

  /** Every A2AAgentDef name (`GET /v1/_a2aagentdef/names`). */
  async listA2AAgentDefNames(opts?: { tenant?: string; signal?: AbortSignal }): Promise<DefNamesResponse> {
    return this.listDefNames<DefNamesResponse>("a2aagentdef", opts);
  }

  /** Every WebhookDef name (`GET /v1/_webhookdef/names`). */
  async listWebhookDefNames(opts?: { tenant?: string; signal?: AbortSignal }): Promise<DefNamesResponse> {
    return this.listDefNames<DefNamesResponse>("webhookdef", opts);
  }

  /** Every MemoryBackendDef name (`GET /v1/_memorybackenddef/names`). */
  async listMemoryBackendDefNames(opts?: { tenant?: string; signal?: AbortSignal }): Promise<DefNamesResponse> {
    return this.listDefNames<DefNamesResponse>("memorybackenddef", opts);
  }

  /** Every DocumentSourceDef name (`GET /v1/_documentsourcedef/names`). */
  async listDocumentSourceDefNames(opts?: { tenant?: string; signal?: AbortSignal }): Promise<DefNamesResponse> {
    return this.listDefNames<DefNamesResponse>("documentsourcedef", opts);
  }

  /** Every OperatorTokenDef name (`GET /v1/_operatortokendef/names`), one row
   *  per (tenant, name), with its subject, token counts and current def_id —
   *  never a token. **Admin token only**: token
   *  minting stays operator-only, so a `substrate:tenant` token is refused
   *  with 403. */
  async listOperatorTokenDefNames(
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<OperatorTokenDefNamesResponse> {
    return this.listDefNames<OperatorTokenDefNamesResponse>("operatortokendef", opts);
  }

  // ---- Access control: groups, rule lists, bindings, decisions (RFC EY / EZ) ----
  //
  // Groups, lists and bindings are the tenant operator's: a `substrate:tenant`
  // token, an admin, or the legacy shared token. Any other principal is
  // refused with 403 (InsufficientScopeError). Every call acts in the caller's
  // own tenant; `tenant` is an admin's focus on another one and is ignored for
  // a tenant operator. Rows the config declares are listed beside the stored
  // ones with `source: "config"`; they cannot be written here. Every write
  // takes effect on every replica at once. A rule that refuses a call throws
  // AclDeniedError (403 `acl_denied`) naming the rules that decided.
  //
  // The decision questions (authzEvaluation / authzEvaluations / authzExplain
  // / authzSimulate) are open to any principal about itself; naming another
  // subject of the tenant needs a tenant operator (403 `authz_subject`).
  // Every call here needs a persistent store (503 otherwise) and is refused
  // from inside a run.

  /** `path` with the admin tenant focus and any extra query parameters. */
  private aclPath(path: string, tenant?: string, extra?: Record<string, string>): string {
    const q = new URLSearchParams(extra);
    if (tenant) q.set("tenant", tenant);
    const qs = q.toString();
    return qs ? `${path}?${qs}` : path;
  }

  /** Every group of the tenant, stored and config-declared, sorted by name
   *  (`GET /v1/_groups`). */
  async listGroups(opts?: { tenant?: string; signal?: AbortSignal }): Promise<GroupListResponse> {
    return jsonFetch<GroupListResponse>(this.ctx, this.aclPath("/v1/_groups", opts?.tenant), opts);
  }

  /** One stored group with its direct members and the groups it is inside of
   *  (`GET /v1/_groups/{name}`). A config-only group is not stored and raises
   *  NotFoundError; {@link LoomcycleClient.getGroupEffective} covers it. */
  async getGroup(name: string, opts?: { tenant?: string; signal?: AbortSignal }): Promise<GroupDetail> {
    return jsonFetch<GroupDetail>(
      this.ctx,
      this.aclPath(`/v1/_groups/${encodeURIComponent(name)}`, opts?.tenant),
      opts,
    );
  }

  /** Every user the group holds, through nested groups at any depth and
   *  config-declared members included (`GET /v1/_groups/{name}/effective`). */
  async getGroupEffective(
    name: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<GroupEffective> {
    return jsonFetch<GroupEffective>(
      this.ctx,
      this.aclPath(`/v1/_groups/${encodeURIComponent(name)}/effective`, opts?.tenant),
      opts,
    );
  }

  /** Create a group, or update its description and `external_id` if the name
   *  exists (`POST /v1/_groups`). A group with an `external_id` is owned by an
   *  identity provider: a later write to it raises a 409 LoomcycleError with
   *  code `group_external`. An `external_id` on a group a password gate
   *  lists in `manager_groups` (its `manager_of_gates`) is refused with 409
   *  `group_is_manager_group`. */
  async createGroup(
    body: CreateGroupBody,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<GroupRow> {
    return postJSON<GroupRow>(this.ctx, this.aclPath("/v1/_groups", opts?.tenant), body, opts);
  }

  /** Delete a group and every membership edge naming it
   *  (`DELETE /v1/_groups/{name}`). Bindings to it stay and apply to no one.
   *  NotFoundError when there is no such group. */
  async deleteGroup(
    name: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<{ deleted: string }> {
    return deleteJSON<{ deleted: string }>(
      this.ctx,
      this.aclPath(`/v1/_groups/${encodeURIComponent(name)}`, opts?.tenant),
      opts,
    );
  }

  /** Add a user or a group to a group (`POST /v1/_groups/{name}/members`). A
   *  group member nests: its members are in this group too. The server
   *  refuses an edge that would close a cycle or nest too deep (400), one
   *  that exists (409 `group_member_exists`), a delegated writer adding
   *  itself (403 `acl_self_elevation`), and a group edge either end of which
   *  is a password gate's manager group (409 `group_is_manager_group`). */
  async addGroupMember(
    name: string,
    member: { kind: GroupMemberKind; id: string },
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<GroupMemberChange> {
    return postJSON<GroupMemberChange>(
      this.ctx,
      this.aclPath(`/v1/_groups/${encodeURIComponent(name)}/members`, opts?.tenant),
      { kind: member.kind, id: member.id },
      opts,
    );
  }

  /** Remove one membership edge
   *  (`DELETE /v1/_groups/{name}/members/{kind}/{id}`). NotFoundError when
   *  there is no such edge. */
  async removeGroupMember(
    name: string,
    kind: GroupMemberKind,
    id: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<GroupMemberChange> {
    const path = `/v1/_groups/${encodeURIComponent(name)}/members/${encodeURIComponent(kind)}/${encodeURIComponent(id)}`;
    return deleteJSON<GroupMemberChange>(this.ctx, this.aclPath(path, opts?.tenant), opts);
  }

  /** The AclDef family, op-dispatched — the same ops the gRPC `AclDef` RPC
   *  and the MCP `acldef` tool take. Every op but `names` posts to
   *  `POST /v1/_acldef`; `names` reads `GET /v1/_acldef/names`, which is
   *  where that op lives on HTTP. The response varies by op; the typed
   *  helpers below return each op's shape. */
  async aclDef(
    input: AclDefInput,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<unknown> {
    if (input.op === "names") return this.listAclDefNames(opts);
    return postJSON<unknown>(this.ctx, this.aclPath("/v1/_acldef", opts?.tenant), input, opts);
  }

  /** Every rule list of the tenant, stored and config-declared, plus the
   *  built-in baselines (`aclDef` op `list`). Retired lists only with
   *  `includeRetired`. */
  async listAclDefs(opts?: {
    includeRetired?: boolean;
    tenant?: string;
    signal?: AbortSignal;
  }): Promise<AclDefListResponse> {
    const input: AclDefInput = { op: "list" };
    if (opts?.includeRetired) input.include_retired = true;
    return (await this.aclDef(input, opts)) as AclDefListResponse;
  }

  /** One rule list, retired or not (`aclDef` op `get`). A config-declared
   *  list is returned with `source: "config"`. NotFoundError when absent. */
  async getAclDef(name: string, opts?: { tenant?: string; signal?: AbortSignal }): Promise<AclDefRow> {
    return (await this.aclDef({ op: "get", name }, opts)) as AclDefRow;
  }

  /** Create or replace a rule list by name (`aclDef` op `put`): bumps its
   *  version and un-retires it. The rules are validated first; a list the
   *  engine could not enforce is refused with 400. A delegated writer may
   *  not rewrite a list bound to itself (403 `acl_self_elevation`). An allow
   *  rule in a list that a binding with `except_groups` binds is refused
   *  with 409 `list_has_exemptions` (RFC HT D2). */
  async putAclDef(
    body: { name: string; rules: AclRule[]; description?: string },
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<AclDefRow> {
    const input: AclDefInput = { op: "put", name: body.name, rules: body.rules };
    if (body.description !== undefined) input.description = body.description;
    return (await this.aclDef(input, opts)) as AclDefRow;
  }

  /** Retire a rule list (`aclDef` op `retire`). Bindings to it stay and match
   *  nothing; a later `putAclDef` of the name brings it back. NotFoundError
   *  when there is no live list of that name. */
  async retireAclDef(
    name: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<{ retired: string }> {
    return (await this.aclDef({ op: "retire", name }, opts)) as { retired: string };
  }

  /** Check rules without storing them (`aclDef` op `validate`). Rules the
   *  engine refuses raise InvalidArgumentError (code `acl_invalid`) naming
   *  the fault. */
  async validateAclRules(
    rules: AclRule[],
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<AclValidateResult> {
    return (await this.aclDef({ op: "validate", rules }, opts)) as AclValidateResult;
  }

  /** The resource types, verbs and transports a rule may name (`aclDef` op
   *  `catalog`). */
  async getAclCatalog(opts?: { tenant?: string; signal?: AbortSignal }): Promise<AclCatalog> {
    return (await this.aclDef({ op: "catalog" }, opts)) as AclCatalog;
  }

  /** Every live rule-list name a binding in the tenant can reach, stored and
   *  config-declared, sorted (`GET /v1/_acldef/names`). */
  async listAclDefNames(opts?: { tenant?: string; signal?: AbortSignal }): Promise<AclDefNamesResponse> {
    return jsonFetch<AclDefNamesResponse>(this.ctx, this.aclPath("/v1/_acldef/names", opts?.tenant), opts);
  }

  /** Every binding of the tenant, stored and config-declared
   *  (`GET /v1/_aclbinding`). Retired ones only with `includeRetired`. */
  async listAclBindings(opts?: {
    includeRetired?: boolean;
    tenant?: string;
    signal?: AbortSignal;
  }): Promise<AclBindingListResponse> {
    const extra = opts?.includeRetired ? { include_retired: "1" } : undefined;
    return jsonFetch<AclBindingListResponse>(this.ctx, this.aclPath("/v1/_aclbinding", opts?.tenant, extra), opts);
  }

  /** Bind a rule list to a subject (`POST /v1/_aclbinding`). The list must
   *  exist and `expires_at` must be in the future, or InvalidArgumentError
   *  (code `acl_binding_invalid`). A delegated writer may not bind itself, a
   *  group it is in, its token or its tenant (403 `acl_self_elevation`).
   *  `except_groups` on a list with an allow rule is 400
   *  `exemption_on_allow_list`, and one naming a group the tenant does not
   *  have is 400 `except_group_not_found`. A group binding to a password
   *  gate's manager group is 409 `group_is_manager_group`. An empty
   *  `subject_id` / `expires_at` / `except_groups` is left out of the
   *  request. */
  async createAclBinding(
    body: CreateAclBindingBody,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<AclBinding> {
    const out: CreateAclBindingBody = { acl: body.acl, subject_kind: body.subject_kind };
    if (body.subject_id) out.subject_id = body.subject_id;
    if (body.expires_at) out.expires_at = body.expires_at;
    if (body.except_groups?.length) out.except_groups = body.except_groups;
    return postJSON<AclBinding>(this.ctx, this.aclPath("/v1/_aclbinding", opts?.tenant), out, opts);
  }

  /** Retire a binding by its `binding_id` (`DELETE /v1/_aclbinding/{id}`).
   *  NotFoundError when there is no live binding of that id. A config
   *  binding has no id and cannot be retired here. */
  async deleteAclBinding(
    bindingId: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<{ retired: string }> {
    return deleteJSON<{ retired: string }>(
      this.ctx,
      this.aclPath(`/v1/_aclbinding/${encodeURIComponent(bindingId)}`, opts?.tenant),
      opts,
    );
  }

  /** May the subject do this? (`POST /v1/_authz/evaluation`, AuthZEN 1.0).
   *  Omit `subject` to ask about yourself. */
  async authzEvaluation(
    req: AuthzEvaluationRequest,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<AuthzDecision> {
    return postJSON<AuthzDecision>(this.ctx, this.aclPath("/v1/_authz/evaluation", opts?.tenant), req, opts);
  }

  /** Up to 256 questions for one subject in one call
   *  (`POST /v1/_authz/evaluations`); decisions come back in order. */
  async authzEvaluations(
    req: AuthzEvaluationsRequest,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<AuthzEvaluationsResponse> {
    return postJSON<AuthzEvaluationsResponse>(
      this.ctx,
      this.aclPath("/v1/_authz/evaluations", opts?.tenant),
      req,
      opts,
    );
  }

  /** A decision with its working: every rule read for the resource's type
   *  and why it did or did not match (`POST /v1/_authz/explain`). */
  async authzExplain(
    req: AuthzEvaluationRequest,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<AuthzExplainResponse> {
    return postJSON<AuthzExplainResponse>(this.ctx, this.aclPath("/v1/_authz/explain", opts?.tenant), req, opts);
  }

  /** What a draft of lists and bindings would decide, beside what is decided
   *  now (`POST /v1/_authz/simulate`). Nothing is written. */
  async authzSimulate(
    req: AuthzSimulateRequest,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<AuthzSimulateResponse> {
    return postJSON<AuthzSimulateResponse>(this.ctx, this.aclPath("/v1/_authz/simulate", opts?.tenant), req, opts);
  }

  // ---- Schedules admin (GET/POST /v1/_schedules/...) ----
  //
  // What the Web UI's schedules page drives: the merged list, one schedule's
  // runtime state, and run-now / pause / resume. Authoring stays on
  // {@link LoomcycleClient.scheduleDef}. The per-schedule methods take the
  // ScheduleDef's `active_def_id`; a static yaml schedule has none to give, and
  // a tenant token reaching another tenant's def gets the same 404 as an
  // unknown one ({@link NotFoundError}).

  /** Every schedule: static yaml `scheduled_runs` and ScheduleDefs, merged by
   *  name (`GET /v1/_schedules/list-all`), sorted by name. A tenant token sees
   *  only its own tenant's ScheduleDefs — static schedules are operator
   *  automation and appear only for an admin, who may focus one tenant with
   *  `tenant`. */
  async listAllSchedules(
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<ScheduleListResponse> {
    const q = opts?.tenant ? `?tenant=${encodeURIComponent(opts.tenant)}` : "";
    return jsonFetch<ScheduleListResponse>(this.ctx, `/v1/_schedules/list-all${q}`, opts);
  }

  /** One schedule's runtime state (`GET /v1/_schedules/{def_id}/state`): last
   *  and next fire, pause, the last slot claim, the catch-up backlog and the
   *  runs it has in flight. 404 when the def has no state row (never promoted,
   *  retired, or not yours). */
  async getScheduleState(defId: string, opts?: { signal?: AbortSignal }): Promise<ScheduleStateView> {
    return jsonFetch<ScheduleStateView>(
      this.ctx,
      `/v1/_schedules/${encodeURIComponent(defId)}/state`,
      opts,
    );
  }

  /** Fire a schedule now (`POST /v1/_schedules/{def_id}/run-now`). The run
   *  starts on the scheduler's next tick, not during this call, and the regular
   *  cadence continues after it. A run already in flight is handled by the
   *  schedule's `concurrency_policy`. 404 for an unknown def. */
  async runScheduleNow(defId: string, opts?: { signal?: AbortSignal }): Promise<ScheduleRunNowResult> {
    return postJSON<ScheduleRunNowResult>(
      this.ctx,
      `/v1/_schedules/${encodeURIComponent(defId)}/run-now`,
      undefined,
      opts,
    );
  }

  /** Pause a schedule indefinitely (`POST /v1/_schedules/{def_id}/pause`) until
   *  {@link LoomcycleClient.resumeSchedule}. Takes no duration: the server sets
   *  `paused_until` about 100 years ahead. Distinct from
   *  {@link LoomcycleClient.pauseRuntime}, which stops the whole runtime. */
  async pauseSchedule(defId: string, opts?: { signal?: AbortSignal }): Promise<SchedulePauseResult> {
    return postJSON<SchedulePauseResult>(
      this.ctx,
      `/v1/_schedules/${encodeURIComponent(defId)}/pause`,
      undefined,
      opts,
    );
  }

  /** Clear a schedule's pause (`POST /v1/_schedules/{def_id}/resume`), so the
   *  scheduler considers it due again; `next_run_at` is left as it was. */
  async resumeSchedule(defId: string, opts?: { signal?: AbortSignal }): Promise<SchedulePauseResult> {
    return postJSON<SchedulePauseResult>(
      this.ctx,
      `/v1/_schedules/${encodeURIComponent(defId)}/resume`,
      undefined,
      opts,
    );
  }

  // ---- RFC AP Agent Teams (TeamDef substrate) ----
  //
  // TeamDefs are agent-team workflow graphs (states + transitions + a per-state
  // handler agent). These mirror the HTTP shapes the Web UI drives; the
  // substrate is tenant-confined (the runtime stamps the caller's authoritative
  // tenant, opaque-404s cross-tenant). All op-dispatch through POST /v1/_teamdef
  // except listTeams, which reads GET /v1/_teamdef/names.

  /** List every team the caller may see (GET /v1/_teamdef/names), each with its
   *  version roll-up. Tenant-scoped server-side. `names` is `null` when empty. */
  async listTeams(opts?: { signal?: AbortSignal }): Promise<ListTeamsResponse> {
    return jsonFetch<ListTeamsResponse>(this.ctx, "/v1/_teamdef/names", opts);
  }

  /** Render a team's active version as a Mermaid `stateDiagram-v2` (op=
   *  render_diagram). `highlightState` optionally marks one state with a bold
   *  outline (e.g. a chunk's current state). */
  async renderTeamDiagram(
    name: string,
    opts?: { signal?: AbortSignal; highlightState?: string },
  ): Promise<TeamDiagram> {
    const body: Record<string, unknown> = { op: "render_diagram", name };
    if (opts?.highlightState) body.highlight_state = opts.highlightState;
    return postJSON<TeamDiagram>(this.ctx, "/v1/_teamdef", body, opts);
  }

  /** Fetch one version's full record incl. the editable `definition` graph
   *  (op=get by def_id). */
  async getTeamDef(defId: string, opts?: { signal?: AbortSignal }): Promise<TeamDefDetail> {
    return postJSON<TeamDefDetail>(this.ctx, "/v1/_teamdef", { op: "get", def_id: defId }, opts);
  }

  /** Author a new TeamDef (op=create). `overlay` is the workflow graph
   *  (`{entry, states, transitions, max_iterations?, colors?}`), validated
   *  server-side — an invalid graph raises {@link SubstrateToolRefusedError}.
   *
   *  `opts.promote` and `opts.description` ride beside `signal`, as on
   *  {@link LoomcycleClient.forkTeam}; each is sent only when set. Omitted,
   *  the server promotes a create (unlike a fork); `promote: false` authors the
   *  version without putting it in force. */
  async createTeam(
    name: string,
    overlay: Record<string, unknown>,
    opts?: CreateTeamOptions,
  ): Promise<CreatedTeam> {
    const body: Record<string, unknown> = { op: "create", name, overlay };
    if (opts?.promote !== undefined) body.promote = opts.promote;
    if (opts?.description !== undefined) body.description = opts.description;
    return postJSON<CreatedTeam>(this.ctx, "/v1/_teamdef", body, { signal: opts?.signal });
  }

  /** Save an edited graph as a NEW version of an existing team (op=fork). With
   *  no `parentDefId` the server forks the name's active def; `overlay` (a full
   *  graph) replaces it. Validated server-side ({@link SubstrateToolRefusedError}).
   *
   *  The fork's own fields ride in `opts` beside `signal` — the pattern
   *  {@link LoomcycleClient.setRunBreakpoints} uses — so existing two- and
   *  three-argument calls are unchanged. `promote: true` puts the new version
   *  in force in the same call; omitted, it is authored but not active. */
  async forkTeam(
    name: string,
    overlay: Record<string, unknown>,
    opts?: ForkTeamOptions,
  ): Promise<CreatedTeam> {
    const body: Record<string, unknown> = { op: "fork", name, overlay };
    if (opts?.promote !== undefined) body.promote = opts.promote;
    if (opts?.parentDefId !== undefined) body.parent_def_id = opts.parentDefId;
    if (opts?.description !== undefined) body.description = opts.description;
    return postJSON<CreatedTeam>(this.ctx, "/v1/_teamdef", body, { signal: opts?.signal });
  }

  /** List every version of ONE team, newest first (op=list) — the lineage
   *  behind {@link LoomcycleClient.listTeams}' roll-up. Tenant-scoped
   *  server-side; a name with no versions returns an empty list rather than
   *  raising. */
  async listTeamVersions(
    name: string,
    opts?: { signal?: AbortSignal },
  ): Promise<TeamVersionList> {
    return postJSON<TeamVersionList>(this.ctx, "/v1/_teamdef", { op: "list", name }, opts);
  }

  /** Point the team's active pointer at one version (op=promote) — what a new
   *  run of the team by NAME will execute.
   *
   *  `forkTeam` defaults to promote:false, so authoring a version and putting
   *  it in force are deliberately two steps: an edited graph can be reviewed,
   *  diagrammed, even run by `defId`, before it becomes what the name means. */
  async promoteTeam(
    defId: string,
    opts?: { signal?: AbortSignal },
  ): Promise<PromotedTeam> {
    return postJSON<PromotedTeam>(this.ctx, "/v1/_teamdef", { op: "promote", def_id: defId }, opts);
  }

  /** Soft-retire one version, or un-retire it (op=retire, `retired` required).
   *
   *  Retiring is REVERSIBLE and version-scoped: the row stays, its history stays
   *  readable, and passing `false` brings it back. Removing a team is
   *  {@link LoomcycleClient.deleteTeam}, which is neither. */
  async retireTeam(
    defId: string,
    retired: boolean,
    opts?: { signal?: AbortSignal },
  ): Promise<RetiredTeam> {
    return postJSON<RetiredTeam>(
      this.ctx,
      "/v1/_teamdef",
      { op: "retire", def_id: defId, retired },
      opts,
    );
  }

  /** Compare a locally computed content hash against the deployed active
   *  version (op=verify) — the drift check for a team kept in source control
   *  and pushed to several deployments.
   *
   *  Never raises for an absent team: a name with no active version answers
   *  `{deployed: false, matches: false}`, which a caller distinguishes from a
   *  deployed version whose hash differs.
   *
   *  Given a {@link TeamDraft} instead of a hash, it checks that UNSAVED team
   *  the way `createTeam` / `forkTeam` would — every check they run, plus
   *  what would make it unrunnable — and returns all the problems at once,
   *  each with the JSON path at fault. Nothing is written. */
  async verifyTeam(
    name: string,
    contentSha256: string,
    opts?: { signal?: AbortSignal },
  ): Promise<TeamVerification>;
  async verifyTeam(
    name: string,
    draft: TeamDraft,
    opts?: { signal?: AbortSignal },
  ): Promise<TeamDraftVerification>;
  async verifyTeam(
    name: string,
    target: string | TeamDraft,
    opts?: { signal?: AbortSignal },
  ): Promise<TeamVerification | TeamDraftVerification> {
    const body: Record<string, unknown> = { op: "verify", name };
    if (typeof target === "string") {
      body.content_sha256 = target;
    } else {
      body.overlay = target.overlay;
      if (target.as) body.as = target.as;
      if (target.parentDefId) body.parent_def_id = target.parentDefId;
      if (target.description) body.description = target.description;
    }
    return postJSON<TeamVerification | TeamDraftVerification>(this.ctx, "/v1/_teamdef", body, opts);
  }

  /** Hard-remove a whole team by name — all versions + the active pointer
   *  (op=delete), scoped to the caller's tenant. Teams are runtime-only, so
   *  this is how an operator clears an obsolete/test team. */
  async deleteTeam(
    name: string,
    opts?: { signal?: AbortSignal },
  ): Promise<{ name: string; deleted: boolean }> {
    return postJSON<{ name: string; deleted: boolean }>(
      this.ctx,
      "/v1/_teamdef",
      { op: "delete", name },
      opts,
    );
  }

  /** Execute a team (op=run) — walk its state graph, spawning each state's agent
   *  until a terminal state, returning the per-state trace. Target the active
   *  version by `name` OR a specific version by `defId`. `input` is the initial
   *  task handed to the entry state's agent. The walk runs under the same
   *  admission a normal run gets (token budget / operator-key / depth). */
  async runTeam(
    target: TeamRunTarget & { mode: "detach" },
    opts?: { signal?: AbortSignal },
  ): Promise<TeamRunDetached>;
  async runTeam(
    target: TeamRunTarget & { mode?: undefined },
    opts?: { signal?: AbortSignal },
  ): Promise<TeamRunResult>;
  // A target whose `mode` is not known statically — one built from a form, a
  // config or a node parameter, typed plain TeamRunTarget — matches neither
  // overload above, and an implementation signature is not callable. This one
  // accepts it and answers the union, which the caller narrows by the `mode`
  // it sent (a deduplicated synchronous answer has no `steps` either).
  async runTeam(
    target: TeamRunTarget,
    opts?: { signal?: AbortSignal },
  ): Promise<TeamRunResult | TeamRunDetached>;
  async runTeam(
    target: TeamRunTarget,
    opts?: { signal?: AbortSignal },
  ): Promise<TeamRunResult | TeamRunDetached> {
    const body: Record<string, unknown> = { op: "run" };
    if (target.name !== undefined) body.name = target.name;
    if (target.defId !== undefined) body.def_id = target.defId;
    if (target.input !== undefined) body.input = target.input;
    if (target.vars !== undefined) body.vars = target.vars;
    if (target.boardChunkId !== undefined) body.board_chunk_id = target.boardChunkId;
    if (target.boardScope !== undefined) body.board_scope = target.boardScope;
    if (target.mode !== undefined) body.mode = target.mode;
    if (target.breakpoints !== undefined) body.breakpoints = target.breakpoints;
    if (target.review !== undefined) body.review = target.review;
    if (target.reviewTtlSeconds !== undefined) body.review_ttl_seconds = target.reviewTtlSeconds;
    if (target.idempotencyKey !== undefined) body.idempotency_key = target.idempotencyKey;
    if (target.interruptOnCap !== undefined) body.interrupt_on_cap = target.interruptOnCap;
    if (target.limits !== undefined) body.limits = target.limits;
    if (target.admission !== undefined) body.admission = target.admission;
    if (target.labels !== undefined) body.labels = target.labels;
    if (target.parentContext !== undefined) body.parent_context = target.parentContext;
    return postJSON<TeamRunResult | TeamRunDetached>(this.ctx, "/v1/_teamdef", body, opts);
  }

  /** Read the debug breakpoints armed on a live team walk
   *  (`GET /v1/runs/{run_id}/breakpoints`), and the review deadline its
   *  member holds get (`review_ttl_seconds`, 0 = none).
   *
   *  404 when no walk is in flight under that run on this replica — loudly,
   *  because an arming that appeared to succeed and then never paused anything
   *  is the worst possible outcome for a debugger. Surface it rather than
   *  treating it as "nothing armed". */
  async getRunBreakpoints(runId: string, opts?: { signal?: AbortSignal }): Promise<TeamBreakpoints> {
    return jsonFetch<TeamBreakpoints>(this.ctx, `/v1/runs/${encodeURIComponent(runId)}/breakpoints`, opts);
  }

  /** Replace the debug breakpoints armed on a live team walk
   *  (`PUT /v1/runs/{run_id}/breakpoints`).
   *
   *  The WHOLE desired set, not a delta: you hold the configuration and push
   *  it, so two operators cannot interleave a read-modify-write. `[]` is the
   *  off switch. A malformed entry is refused whole and leaves the previous
   *  arming exactly as it was.
   *
   *  `"wave"` (or `"wave:before_dispatch"`) pauses a starter, agent or parallel
   *  state before it dispatches, and `"<state>:review"` holds the member runs of a starter,
   *  agent or parallel state for a verdict ({@link LoomcycleClient.reviewRun}).
   *  An arm takes effect at the next point the walk reaches; disarming
   *  RELEASES whatever is still pending rather than stranding it: members held
   *  for review are approved, and a walk parked at a pause goes on as if it
   *  had been answered `continue`.
   *
   *  Each state is checked against the walk's own team, as it is when the run
   *  starts: an entry naming a state the team does not have, a pause or a
   *  review on a consolidator or a state that
   *  runs no member, is refused with 400 `invalid_breakpoint` and the previous
   *  arming is kept — rather than armed and silently never hit.
   *
   *  A pause is read and answered through the run's interrupts.
   *
   *  `opts.reviewTtlSeconds` also replaces the walk's review deadline — a
   *  member hold nobody rules on within it ends rejected; `0` is no deadline.
   *  Omit it to leave the deadline as it is. It applies from each member's
   *  NEXT hold: a hold already in progress keeps the `expires_at` it
   *  announced. A negative or out-of-range value is refused with 400
   *  `invalid_review_ttl`, and so is the set sent with it. Like the
   *  breakpoints, it lives only as long as the walk; a member restored after
   *  a restart keeps the deadline it started with. */
  async setRunBreakpoints(
    runId: string,
    breakpoints: string[],
    opts?: { signal?: AbortSignal; reviewTtlSeconds?: number },
  ): Promise<TeamBreakpoints> {
    const body: Record<string, unknown> = { breakpoints };
    if (opts?.reviewTtlSeconds !== undefined) body.review_ttl_seconds = opts.reviewTtlSeconds;
    return putJSON<TeamBreakpoints>(
      this.ctx,
      `/v1/runs/${encodeURIComponent(runId)}/breakpoints`,
      body,
      { signal: opts?.signal },
    );
  }

  /** Invoke the RFC AL Path VFS tool over HTTP (`POST /v1/_path`). A
   *  Unix-like filesystem over your Memory entries, Volume mounts, and
   *  Documents — address them by human-readable paths (e.g. /docs/launch).
   *  Op-discriminated (`resolve`/`ls`/`stat`/`mkdir`/`mv`/`rm`). Scope
   *  (agent/user/tenant) + tenant are resolved server-side from the
   *  authenticated principal, never the wire.
   *
   *  Response varies per op — an `ls` returns `{path, entries}`, a `resolve`
   *  returns the dirent + resource_ref. Narrow as needed.
   *
   *  Raises {@link SubstrateToolRefusedError} on tool-level refusals (bad
   *  path, rm of a non-empty path without recursive, etc.);
   *  {@link InvalidArgumentError} on 400; {@link AuthError} on 401.
   *
   *  `opts.scopeId` / `opts.tenant` are the RFC AS browse-by-subject overrides
   *  (sent as `?scope_id=` / `?tenant=` query params — the server reads them
   *  from the URL, not the body, and re-checks authorization: a tenant
   *  principal's `tenant` is ignored, `scopeId` picks any subject it may see).
   *  Omit both to browse your own subject (byte-identical to the pre-RFC-AS
   *  request). */
  async path(
    input: PathToolInput,
    opts?: { signal?: AbortSignal; scopeId?: string; tenant?: string },
  ): Promise<PathToolResponse> {
    return postJSON<PathToolResponse>(this.ctx, "/v1/_path", input, {
      signal: opts?.signal,
      query: browseQuery(opts),
    });
  }

  /** Invoke the RFC AK Document tool over HTTP (`POST /v1/_document`). A
   *  chunked-graph document where each chunk is a first-class unit (UUID,
   *  hierarchy, type, fields, graph edges, Markdown body) that agents and
   *  humans co-author. Op-discriminated (16 ops: document/chunk lifecycle,
   *  set_path, edges, query_chunks, type defs, export_md/import_md). Scope
   *  agent/user (tenant deferred); resolved server-side from the principal.
   *
   *  Requires SQL Memory enabled on the sidecar
   *  — the chunk-structure tables live there. Without it the call is refused
   *  ({@link SubstrateToolRefusedError}).
   *
   *  Response varies per op — `create_document` returns
   *  `{document_id, root_chunk_id, ...}`, `query_chunks` returns rows.
   *  {@link InvalidArgumentError} on 400; {@link AuthError} on 401.
   *
   *  `opts.scopeId` / `opts.tenant` are the RFC AS browse-by-subject overrides —
   *  see {@link LoomcycleClient.path}. Omit both to browse your own subject. */
  async document(
    input: DocumentToolInput,
    opts?: { signal?: AbortSignal; scopeId?: string; tenant?: string },
  ): Promise<DocumentToolResponse> {
    return postJSON<DocumentToolResponse>(this.ctx, "/v1/_document", input, {
      signal: opts?.signal,
      query: browseQuery(opts),
    });
  }

  /** Copy a set of documents into another scope (the Document tool's
   *  `copy_documents`, RFC FT). The copies get new ids and carry their history,
   *  tags, images and the relations between them; a relation to a document
   *  outside the set stays in the source and is listed under `dangling`. A dry
   *  run unless `dry_run: false` — run it first. `opts` as on
   *  {@link LoomcycleClient.document}. */
  async copyDocuments(
    input: DocumentCopyInput,
    opts?: { signal?: AbortSignal; scopeId?: string; tenant?: string },
  ): Promise<DocumentTransferResult> {
    return (await this.document(
      { op: "copy_documents", ...input } as DocumentToolInput,
      opts,
    )) as DocumentTransferResult;
  }

  /** Cluster the tenant's documents in one lens into a tree, written as a
   *  draft taxonomy at `/taxonomies/.drafts/<name>` (the Document tool's
   *  `cluster`, RFC HU P5). No model call; the draft is an untyped document
   *  that governs nothing. Writes the draft unless `dry_run: true`. Without
   *  vectors the answer has `vectors: false` and a `note`, and nothing is
   *  written. Always the tenant scope; `opts` as on
   *  {@link LoomcycleClient.document}. */
  async clusterDocuments(
    input: DocumentClusterInput,
    opts?: { signal?: AbortSignal; scopeId?: string; tenant?: string },
  ): Promise<DocumentClusterResult> {
    return (await this.document(
      { op: "cluster", scope: "tenant", ...input } as DocumentToolInput,
      opts,
    )) as DocumentClusterResult;
  }

  /** Merge, move, split or rename the clusters of a draft
   *  {@link LoomcycleClient.clusterDocuments} wrote (the Document tool's
   *  `cluster_edit`, RFC HU P6), keeping each cluster's members and centroid
   *  consistent with its chunk. A failure leaves the draft as it was. Always
   *  the tenant scope; `opts` as on {@link LoomcycleClient.document}. */
  async clusterEdit(
    input: DocumentClusterEditInput,
    opts?: { signal?: AbortSignal; scopeId?: string; tenant?: string },
  ): Promise<DocumentClusterEditResult> {
    return (await this.document(
      { op: "cluster_edit", scope: "tenant", ...input } as DocumentToolInput,
      opts,
    )) as DocumentClusterEditResult;
  }

  /** Restore a deleted document, or one deleted chunk subtree (the Document
   *  tool's `restore_document`, RFC HW). Off-run, the scope's owner, the
   *  tenant's operator and the admin may restore, with the access-control
   *  `delete` permission; a name or key another document took since the delete
   *  is refused, naming it — pass a new `path`. `opts` as on
   *  {@link LoomcycleClient.document}. */
  async restoreDocument(
    input: DocumentRestoreInput,
    opts?: { signal?: AbortSignal; scopeId?: string; tenant?: string },
  ): Promise<DocumentRestoreResult> {
    return (await this.document(
      { op: "restore_document", ...input } as DocumentToolInput,
      opts,
    )) as DocumentRestoreResult;
  }

  /** List the deleted documents and chunk subtrees still restorable (the
   *  Document tool's `list_deleted`, RFC HW), each with when it was deleted, by
   *  whom, when the sweep removes it and the space it holds. Refused when the
   *  caller's access-control rules do not let it read every document of the
   *  scope, so it never shows what the caller may not read. `opts` as on
   *  {@link LoomcycleClient.document}. */
  async listDeletedDocuments(
    input: DocumentListDeletedInput = {},
    opts?: { signal?: AbortSignal; scopeId?: string; tenant?: string },
  ): Promise<DocumentListDeletedResult> {
    return (await this.document(
      { op: "list_deleted", ...input } as DocumentToolInput,
      opts,
    )) as DocumentListDeletedResult;
  }

  /** Move a set of documents into another scope, keeping every id (the
   *  Document tool's `move_documents`, RFC FT). The source is removed only once
   *  the target is checked; an interrupted move finishes when the same call
   *  runs again. A dry run unless `dry_run: false`, which then needs
   *  `expect_count` from the dry run. A relation leaving the set refuses the
   *  move unless `dangling: "drop"`. `opts` as on
   *  {@link LoomcycleClient.document}. */
  async moveDocuments(
    input: DocumentMoveInput,
    opts?: { signal?: AbortSignal; scopeId?: string; tenant?: string },
  ): Promise<DocumentTransferResult> {
    return (await this.document(
      { op: "move_documents", ...input } as DocumentToolInput,
      opts,
    )) as DocumentTransferResult;
  }

  /** The annotations of one chunk, document (`document_id`) or folder
   *  (`level: "path"` with `path`), each marked `stale` or current (the Document
   *  tool's `get_annotation`). Tenant scope; `scope` defaults to `"tenant"`. A
   *  folder's annotation is left out unless the caller may read every document
   *  it covers. `opts` as on {@link LoomcycleClient.document}. */
  async getAnnotation(
    input: { scope?: "tenant"; id?: string; document_id?: string; path?: string; level?: DocumentAnnotationLevel; name?: string },
    opts?: { signal?: AbortSignal; scopeId?: string; tenant?: string },
  ): Promise<{ annotations: DocumentAnnotation[] }> {
    return (await this.document(
      { op: "get_annotation", scope: "tenant", ...input } as DocumentToolInput,
      opts,
    )) as unknown as { annotations: DocumentAnnotation[] };
  }

  /** Page through the tenant's annotations with filters (the Document tool's
   *  `list_annotations`). Pass the answer's `next_cursor` as `after` for the
   *  next page. `opts` as on {@link LoomcycleClient.document}. */
  async listAnnotations(
    input: DocumentListAnnotationsInput = {},
    opts?: { signal?: AbortSignal; scopeId?: string; tenant?: string },
  ): Promise<DocumentListAnnotationsResult> {
    return (await this.document(
      { op: "list_annotations", scope: "tenant", ...input } as DocumentToolInput,
      opts,
    )) as unknown as DocumentListAnnotationsResult;
  }

  /** Write an annotation (the Document tool's `set_annotation`). Without
   *  `inputs_sha256` it is sent as an operator's manual annotation
   *  (`manual: true`), which the annotation pass never overwrites; the operator
   *  plane alone may write one. `opts` as on {@link LoomcycleClient.document}. */
  async annotate(
    input: DocumentAnnotateInput,
    opts?: { signal?: AbortSignal; scopeId?: string; tenant?: string },
  ): Promise<{ annotation: DocumentAnnotation }> {
    const body: Record<string, unknown> = { op: "set_annotation", scope: "tenant", ...input };
    if (input.inputs_sha256 === undefined && input.manual === undefined) {
      body.manual = true;
    }
    return (await this.document(body as DocumentToolInput, opts)) as unknown as { annotation: DocumentAnnotation };
  }

  /** Find the copies in a set of documents (the Document tool's
   *  `find_duplicates`, RFC GB): the same text by sha256, or the same title once
   *  copy markers are stripped, each copy pointed at its original. A report
   *  unless `propose: true`, which files a `duplicate_of` proposal per pair
   *  for review. `opts` as on {@link LoomcycleClient.document}. */
  async findDuplicates(
    input: DocumentFindDuplicatesInput,
    opts?: { signal?: AbortSignal; scopeId?: string; tenant?: string },
  ): Promise<DocumentFindDuplicatesResult> {
    return (await this.document(
      { op: "find_duplicates", ...input } as DocumentToolInput,
      opts,
    )) as DocumentFindDuplicatesResult;
  }

  /** Build the URL of an image chunk's asset (RFC BO) — `GET
   *  /v1/_document/asset/{chunkId}`. Attach the bytes to a chunk with the
   *  `set_asset` op via {@link LoomcycleClient.document}, then read them here.
   *  `scope` is "agent" | "user" | "tenant" (default "user"); `scopeId`/`tenant` are the
   *  RFC AS browse overrides. NOTE: the URL needs the bearer to fetch — use
   *  {@link LoomcycleClient.fetchDocumentAsset} for an authenticated GET (a bare
   *  <img src> can't carry the Authorization header). */
  documentAssetUrl(
    chunkId: string,
    opts?: { scope?: string; scopeId?: string; tenant?: string },
  ): string {
    this.refuseInWorkspace("documentAssetUrl");
    const q = new URLSearchParams({ scope: opts?.scope ?? "user" });
    if (opts?.scopeId) q.set("scope_id", opts.scopeId);
    if (opts?.tenant) q.set("tenant", opts.tenant);
    return `${this.ctx.baseUrl}/v1/_document/asset/${encodeURIComponent(chunkId)}?${q.toString()}`;
  }

  /** Fetch an image chunk's asset bytes (RFC BO) with authentication — returns
   *  the raw {@link Response} so a caller can `.blob()` / `.arrayBuffer()` it.
   *  Adds the bearer header (a bare <img src> can't). Throws on a non-2xx
   *  (a cross-scope / missing asset is an opaque 404). */
  async fetchDocumentAsset(
    chunkId: string,
    opts?: { scope?: string; scopeId?: string; tenant?: string; signal?: AbortSignal },
  ): Promise<Response> {
    const headers: Record<string, string> = {};
    if (this.ctx.authToken) headers.Authorization = `Bearer ${this.ctx.authToken}`;
    const resp = await this.ctx.fetchImpl(this.documentAssetUrl(chunkId, opts), {
      method: "GET",
      headers,
      signal: opts?.signal,
    });
    if (!resp.ok) {
      throw new Error(`fetchDocumentAsset: ${resp.status} ${resp.statusText}`);
    }
    return resp;
  }

  /** Render a document into a file (RFC GR) — `GET
   *  /v1/_document/export/{documentId}`: PDF, Word (.docx), OpenDocument (.odt), EPUB, HTML or Markdown
   *  (a Markdown render of a document with pictures comes back as a zip of the
   *  .md and its pictures; see `mediaType`). `scope` is "user" (default) |
   *  "agent" | "tenant"; `scopeId`/`tenant` are the RFC AS browse overrides.
   *
   *  A refusal raises the typed error for its status, as every method does:
   *  {@link InvalidArgumentError} on 400, {@link NotFoundError} on 404 (another
   *  scope's document reads as missing), {@link RequestTooLargeError} on 413,
   *  {@link UnavailableError} on 503 (busy, or e.g. no typesetter for PDF);
   *  the error's `code` is the server's code. */
  async exportDocument(
    documentId: string,
    format: DocumentExportFormat,
    opts?: DocumentExportOptions,
  ): Promise<DocumentExport> {
    const q = new URLSearchParams({ format, scope: opts?.scope ?? "user" });
    if (opts?.scopeId) q.set("scope_id", opts.scopeId);
    if (opts?.tenant) q.set("tenant", opts.tenant);
    if (opts?.chunk) q.set("chunk", opts.chunk);
    if (opts?.toc) q.set("toc", "true");
    if (opts?.titlePage) q.set("title_page", "true");
    if (opts?.pageSize) q.set("page_size", opts.pageSize);
    if (opts?.language) q.set("language", opts.language);
    if (opts?.provenance === false) q.set("provenance", "false");
    if (opts?.metadata) q.set("metadata", opts.metadata);
    if (opts?.style) q.set("style", opts.style);
    const headers: Record<string, string> = {};
    if (this.ctx.authToken) headers.Authorization = `Bearer ${this.ctx.authToken}`;
    const resp = await this.ctx.fetchImpl(
      `${this.ctx.baseUrl}/v1/_document/export/${encodeURIComponent(documentId)}?${q.toString()}`,
      { method: "GET", headers, signal: opts?.signal },
    );
    if (!resp.ok) {
      await raiseFromResponse(resp);
    }
    const blob = await resp.blob();
    const renderId = resp.headers.get("X-Loomcycle-Render-Id") ?? undefined;
    return {
      blob,
      filename: dispositionFilename(resp.headers.get("Content-Disposition")) ?? `${documentId}.${format}`,
      mediaType: resp.headers.get("Content-Type") ?? "",
      ...(renderId ? { renderId } : {}),
    };
  }

  /** Invoke the RFC BE History tool over HTTP (`POST /v1/_history`). Browse,
   *  search, and annotate PAST CHATS — a chat is a session (it may span
   *  several runs). Op-discriminated (`list`/`get`/`search`/`rename`/
   *  `annotate`/`pin`/`archive`/`recap`/`resume`).
   *
   *  The owner is resolved server-side from the authenticated principal, NEVER
   *  the wire: `scope:"user"` keys on your own subject, `scope:"tenant"` on your
   *  tenant. The cross-tenant `scope:"global"` is admin-only — a tenant operator
   *  requesting it is refused ({@link SubstrateToolRefusedError}).
   *
   *  Response varies per op — `list`/`search` return `{scope, chats, total}`,
   *  `get` returns the chat metadata + transcript (or Markdown when
   *  `format:"markdown"`), `recap` returns a summary. Narrow as needed.
   *
   *  Raises {@link SubstrateToolRefusedError} on tool-level refusals (unknown
   *  session, disallowed scope); {@link InvalidArgumentError} on 400;
   *  {@link AuthError} on 401. */
  async history(
    input: HistoryToolInput,
    opts?: { signal?: AbortSignal },
  ): Promise<HistoryToolResponse> {
    return postJSON<HistoryToolResponse>(this.ctx, "/v1/_history", input, opts);
  }

  /** Invoke the Evaluation tool outside a run (`POST /v1/_evaluation`):
   *  record scores against runs and read them back. Op-discriminated
   *  (`submit` / `get` / `list_for_run` / `list_for_def` / `aggregate`); the
   *  return type follows the op. The `*Evaluation*` methods below are the same
   *  call with positional arguments.
   *
   *  What a token may do: `substrate:tenant` every op, inside its own tenant;
   *  admin every op, in every tenant; any other token (an isolated
   *  `substrate:user`, a tenant member) `submit_self` only, which a call from
   *  outside a run cannot use — it is not the run's agent — so each op is
   *  refused. A token without `runs:read` gets a 403.
   *
   *  Another tenant's evaluation or run reads exactly like one that does not
   *  exist. Raises {@link SubstrateToolRefusedError} on a tool refusal (an
   *  unknown id, an op the token may not use); {@link InvalidArgumentError}
   *  on 400; {@link AuthError} on 401. */
  async evaluation(
    input: EvaluationSubmitInput,
    opts?: { signal?: AbortSignal },
  ): Promise<EvaluationSubmitResult>;
  async evaluation(
    input: EvaluationGetInput,
    opts?: { signal?: AbortSignal },
  ): Promise<EvaluationRecord>;
  async evaluation(
    input: EvaluationListForRunInput,
    opts?: { signal?: AbortSignal },
  ): Promise<EvaluationListForRunResult>;
  async evaluation(
    input: EvaluationListForDefInput,
    opts?: { signal?: AbortSignal },
  ): Promise<EvaluationListForDefResult>;
  async evaluation(
    input: EvaluationAggregateInput,
    opts?: { signal?: AbortSignal },
  ): Promise<EvaluationAggregate>;
  async evaluation(
    input: EvaluationInput,
    opts?: { signal?: AbortSignal },
  ): Promise<
    | EvaluationSubmitResult
    | EvaluationRecord
    | EvaluationListForRunResult
    | EvaluationListForDefResult
    | EvaluationAggregate
  >;
  async evaluation(
    input: EvaluationInput,
    opts?: { signal?: AbortSignal },
  ): Promise<
    | EvaluationSubmitResult
    | EvaluationRecord
    | EvaluationListForRunResult
    | EvaluationListForDefResult
    | EvaluationAggregate
  > {
    return postJSON(this.ctx, "/v1/_evaluation", input, opts);
  }

  /** Record a score against a run — `evaluation({op:"submit"})`. Scores are
   *  additive: a second submit records another evaluation. */
  async submitEvaluation(
    runId: string,
    score: number,
    opts?: {
      dimensions?: Record<string, number>;
      judgement?: unknown;
      rationale?: string;
      signal?: AbortSignal;
    },
  ): Promise<EvaluationSubmitResult> {
    const input: EvaluationSubmitInput = { op: "submit", run_id: runId, score };
    if (opts?.dimensions !== undefined) input.dimensions = opts.dimensions;
    if (opts?.judgement !== undefined) input.judgement = opts.judgement;
    if (opts?.rationale !== undefined) input.rationale = opts.rationale;
    return this.evaluation(input, { signal: opts?.signal });
  }

  /** One evaluation by id — `evaluation({op:"get"})`. */
  async getEvaluation(
    evalId: string,
    opts?: { signal?: AbortSignal },
  ): Promise<EvaluationRecord> {
    return this.evaluation({ op: "get", eval_id: evalId }, opts);
  }

  /** Every evaluation of one run — `evaluation({op:"list_for_run"})`. */
  async listEvaluationsForRun(
    runId: string,
    opts?: { limit?: number; signal?: AbortSignal },
  ): Promise<EvaluationListForRunResult> {
    const input: EvaluationListForRunInput = { op: "list_for_run", run_id: runId };
    if (opts?.limit !== undefined) input.limit = opts.limit;
    return this.evaluation(input, { signal: opts?.signal });
  }

  /** Every evaluation of one definition version, in your tenant —
   *  `evaluation({op:"list_for_def"})`. */
  async listEvaluationsForDef(
    defId: string,
    opts?: { limit?: number; signal?: AbortSignal },
  ): Promise<EvaluationListForDefResult> {
    const input: EvaluationListForDefInput = { op: "list_for_def", def_id: defId };
    if (opts?.limit !== undefined) input.limit = opts.limit;
    return this.evaluation(input, { signal: opts?.signal });
  }

  /** A definition's scores rolled up — `evaluation({op:"aggregate"})`.
   *  `includeLineage` adds the ancestors' evaluations along parent_def_id. */
  async aggregateEvaluations(
    defId: string,
    opts?: { includeLineage?: boolean; signal?: AbortSignal },
  ): Promise<EvaluationAggregate> {
    const input: EvaluationAggregateInput = { op: "aggregate", def_id: defId };
    if (opts?.includeLineage !== undefined) input.include_lineage = opts.includeLineage;
    return this.evaluation(input, { signal: opts?.signal });
  }

  /** List the PERSISTENT volume universe for the caller's tenant — every
   *  static volume (the shared bind floor, `source: "static"`, read-only)
   *  plus the tenant's own dynamic VolumeDefs (`source: "dynamic"`). Host
   *  paths are redacted (`""`) for a non-operator (tenant) caller.
   *
   *  Wraps `GET /v1/_volumes` (RFC AH Phase 4). Bearer-authed; tenant-scoped
   *  from the authoritative principal. */
  async listVolumes(opts?: {
    signal?: AbortSignal;
  }): Promise<PersistentVolumesResponse> {
    return jsonFetch<PersistentVolumesResponse>(this.ctx, "/v1/_volumes", opts);
  }

  /** List the LIVE ephemeral (run-scoped) volumes for the caller's tenant —
   *  created mid-run, inherited by sub-agents, auto-purged when the run
   *  completes. Host paths are redacted (`""`) for a non-operator caller.
   *
   *  Wraps `GET /v1/_volumes/ephemeral` (RFC AH Phase 4). Bearer-authed;
   *  tenant-scoped from the authoritative principal. */
  async listEphemeralVolumes(opts?: {
    signal?: AbortSignal;
  }): Promise<EphemeralVolumesResponse> {
    return jsonFetch<EphemeralVolumesResponse>(this.ctx, "/v1/_volumes/ephemeral", opts);
  }

  // ---- v0.10.3 Library v2 enumeration (read-only, merged yaml+substrate) ----

  /** List every agent the runtime knows about — yaml-static + dynamic
   *  AgentDefs merged into one envelope per name. Each entry carries
   *  `source: "static-only" | "dynamic-only" | "both"` so callers can
   *  badge / filter by origin. Static-source entries inline the
   *  yaml-side definition body in `static_definition`; dynamic-only
   *  entries omit it (fetch the active version's body via
   *  `agentDef({op: "get", name})` when needed).
   *
   *  Wraps the v0.9.3 endpoint `GET /v1/_library/agents`. Bearer-authed.
   *  Deterministic alphabetical sort by name.
   *
   *  Typical use: populate an integration's "which agent to dispatch?"
   *  dropdown (n8n, Slack slash commands, custom workflow editors).
   *
   *  Raises {@link AuthError} on 401; {@link UnavailableError} on 503
   *  (store unwired in test configurations). */
  async listLibraryAgents(opts?: {
    signal?: AbortSignal;
  }): Promise<LibraryListResponse<LibraryAgentDefinition>> {
    return jsonFetch<LibraryListResponse<LibraryAgentDefinition>>(
      this.ctx,
      "/v1/_library/agents",
      opts,
    );
  }

  /** List every skill the runtime knows about — bundled skills (Approach
   *  A) + filesystem overlay + dynamic SkillDefs merged into one
   *  envelope per name. See {@link LoomcycleClient.listLibraryAgents}
   *  for the source-tagging contract; the only difference is the
   *  `static_definition` shape ({@link LibrarySkillDefinition}).
   *
   *  Wraps `GET /v1/_library/skills` (v0.9.3). */
  async listLibrarySkills(opts?: {
    signal?: AbortSignal;
  }): Promise<LibraryListResponse<LibrarySkillDefinition>> {
    return jsonFetch<LibraryListResponse<LibrarySkillDefinition>>(
      this.ctx,
      "/v1/_library/skills",
      opts,
    );
  }

  /** List every MCP server the runtime knows about — yaml-declared
   *  servers + dynamic MCPServerDef registrations merged into one
   *  envelope per name. Static entries additionally inline the cached
   *  `discovered_tools` snapshot when the pool inspector is wired
   *  AND the pool has finished init for that server (omitted otherwise
   *  — re-check after the pool finishes).
   *
   *  Wraps `GET /v1/_library/mcp-servers` (v0.9.3). */
  async listLibraryMcpServers(opts?: {
    signal?: AbortSignal;
  }): Promise<LibraryListResponse<LibraryMcpServerDefinition>> {
    return jsonFetch<LibraryListResponse<LibraryMcpServerDefinition>>(
      this.ctx,
      "/v1/_library/mcp-servers",
      opts,
    );
  }

  // ---- v0.11.0 LLM Gateway ----

  /** Non-streaming LLM chat completion via the gateway endpoint.
   *  Wraps `POST /v1/_llm/chat` with `stream: false`. The gateway
   *  resolves a provider per the routing precedence
   *  (explicit-pin > explicit-provider > explicit-model > resolver
   *  default), invokes it directly (no agent loop), and returns the
   *  aggregated response with usage counters + the chosen
   *  provider/model echoed back.
   *
   *  Use this when you want loomcycle's routing benefits (one
   *  credential, one quota, one observability surface across
   *  providers) without paying for the agent runtime overhead.
   *  Tool-calling works: pass `tools[]` and read `tool_use` content
   *  blocks back; the per-provider schema translation is handled by
   *  the substrate's existing driver layer.
   *
   *  Raises {@link AuthError} on 401; {@link UnavailableError} on 503
   *  (resolver not configured, store unwired);
   *  {@link InvalidArgumentError} on 400 (bad request shape). */
  async llmChat(opts: LLMChatOptions): Promise<LLMChatResponse> {
    const body = serializeLLMOptions(opts, false);
    return postJSON<LLMChatResponse>(this.ctx, "/v1/_llm/chat", body, {
      signal: opts.signal,
    });
  }

  /** Streaming LLM chat completion. Wraps `POST /v1/_llm/chat` with
   *  `stream: true`. Yields one {@link LLMChatStreamItem} per SSE
   *  frame in Anthropic-style: provider_chosen first, then
   *  content_block_start / content_block_delta / content_block_stop
   *  pairs, then message_delta + done.
   *
   *  Iteration terminates when the gateway closes the stream. On a
   *  terminal error the gateway emits an `error` frame; the iterator
   *  yields it and the caller decides whether to throw.
   *
   *  Use this for live token streaming into LangChain BaseChatModel
   *  `_stream` callbacks. */
  async *llmStream(opts: LLMChatOptions): AsyncIterable<LLMChatStreamItem> {
    const body = serializeLLMOptions(opts, true);
    const resp = await this.ctx.fetchImpl(this.ctx.baseUrl + "/v1/_llm/chat", {
      method: "POST",
      headers: {
        ...authHeaders(this.ctx),
        "Content-Type": "application/json",
        Accept: "text/event-stream",
      },
      body: JSON.stringify(body),
      signal: opts.signal,
    });
    if (!resp.ok) {
      await raiseFromResponse(resp);
    }
    if (!resp.body) {
      throw new Error("llmStream: response has no body");
    }
    const reader = resp.body.getReader();
    yield* parseLLMStreamFrames(reader);
  }

  // ---- v0.11.4 OpenAI Embeddings compatibility shim ----

  /** Compute embedding vectors via the OpenAI-compatible
   *  `/v1/embeddings` endpoint. Dispatches to the single configured
   *  `providers.Embedder` (the same instance Memory tool uses for
   *  `embed:true` internally). No resolver path, no tier overlay,
   *  no streaming — embeddings are synchronous.
   *
   *  Accepts `input` as a string OR string array. Tokenized inputs
   *  (number arrays) are refused at the server boundary — send text.
   *  `encoding_format: "base64"` packs each float32 little-endian
   *  then base64-encodes (saves ~25% wire bytes on 1536-dim
   *  vectors); "float" (default) emits each vector as a JSON array.
   *
   *  Raises {@link AuthError} on 401; {@link UnavailableError} on
   *  503 (no embedder configured — set memory.embedder.* in
   *  loomcycle.yaml); {@link InvalidArgumentError} on 400 (bad
   *  request shape). */
  async embeddings(opts: LLMEmbeddingsOptions): Promise<LLMEmbeddingsResponse> {
    const { signal: _signal, ...body } = opts;
    return postJSON<LLMEmbeddingsResponse>(this.ctx, "/v1/embeddings", body, {
      signal: opts.signal,
    });
  }

  // ---- Internal helpers ----

  /** Shared SSE POST → stream-of-AgentEvent path. Used by
   *  runStreaming + continueSession.
   *
   *  When `debug` is true, the iterator yields a synthetic
   *  `{ type: "_meta", meta_subtype: "stream_open" }` before any real
   *  events AND a `{ type: "_meta", meta_subtype: "stream_close",
   *  meta_reason }` on EOF / abort / error. The default is silent
   *  (matches pre-v0.9.x behaviour). */
  /** GET-based SSE stream (RFC AI re-attach). The interactive re-attach
   *  endpoint is a GET with a query string, not a POST body, so it can't reuse
   *  streamSSE; the parse + error handling are identical otherwise. No debug
   *  shape — re-attach is a plain tail. */
  private async *streamSSEGet(
    path: string,
    signal?: AbortSignal,
  ): AsyncIterable<AgentEvent> {
    const headers: Record<string, string> = {
      Accept: "text/event-stream, application/json",
    };
    if (this.ctx.authToken) headers.Authorization = `Bearer ${this.ctx.authToken}`;
    const resp = await this.ctx.fetchImpl(this.ctx.baseUrl + path, {
      method: "GET",
      headers,
      signal,
    });
    if (!resp.ok) {
      await raiseFromResponse(resp);
    }
    if (!resp.body) {
      throw new Error("loomcycle: response has no body");
    }
    yield* parseSSE(resp.body.getReader());
  }

  private async *streamSSE(
    path: string,
    body: Record<string, unknown>,
    signal?: AbortSignal,
    debug?: boolean,
  ): AsyncIterable<AgentEvent> {
    const headers: Record<string, string> = {
      "Content-Type": "application/json",
      // Accept BOTH text/event-stream (the success path) AND
      // application/json (the error path — non-2xx responses come
      // back as JSON so raiseFromResponse can extract typed errors).
      // Per the Streamable HTTP spec; strict reverse proxies in
      // front of the sidecar 406 otherwise. Same rationale as the
      // v0.8.x MCP HTTP-transport hardening note in CLAUDE.md.
      Accept: "text/event-stream, application/json",
    };
    if (this.ctx.authToken) headers.Authorization = `Bearer ${this.ctx.authToken}`;

    const resp = await this.ctx.fetchImpl(this.ctx.baseUrl + path, {
      method: "POST",
      headers,
      body: JSON.stringify(body),
      signal,
    });

    if (!resp.ok) {
      await raiseFromResponse(resp);
    }
    if (!resp.body) {
      throw new Error("loomcycle: response has no body");
    }

    if (!debug) {
      // Silent default — pre-v0.9.x shape.
      yield* parseSSE(resp.body.getReader());
      return;
    }

    // Debug shape: synthetic open + close around the real stream.
    // The open frame carries no meta_reason — the frame itself IS the
    // signal. The close frame's meta_reason distinguishes normal EOF
    // from caller-side abort or a typed-error throw mid-stream.
    //
    // Close is emitted on both paths via try/catch/throw: success path
    // emits AFTER the try block; error path emits INSIDE the catch
    // before re-throwing. NOT a try/finally — the duplication is
    // intentional so the close-then-throw ordering is explicit and
    // a refactor adding `finally` doesn't accidentally double-emit.
    yield { type: "_meta", meta_subtype: "stream_open" };
    let closeReason = "eof";
    try {
      yield* parseSSE(resp.body.getReader());
    } catch (e) {
      // Capture the error type for the close frame, then re-throw so
      // typed-error handling at the consumer site still works.
      closeReason =
        e && typeof e === "object" && "name" in e
          ? String((e as { name: string }).name)
          : "error";
      yield {
        type: "_meta",
        meta_subtype: "stream_close",
        meta_reason: closeReason,
      };
      throw e;
    }
    yield {
      type: "_meta",
      meta_subtype: "stream_close",
      meta_reason: closeReason,
    };
  }

  // ---- v0.9.x n8n RFC Phase 0 ----

  /** List every operator-declared channel with aggregate stats
   *  (message_count, oldest_visible_at, newest_visible_at).
   *  Channels with no published messages still appear with
   *  message_count=0. Orphaned message rows for un-declared channels
   *  also appear (forensic visibility). Mirrors GET /v1/_channels. */
  async listChannels(opts?: {
    signal?: AbortSignal;
  }): Promise<ListChannelsResponse> {
    return await jsonFetch<ListChannelsResponse>(
      this.ctx,
      "/v1/_channels",
      opts,
    );
  }

  // ---- v0.9.x Channel CRUD ----
  //
  // Four bearer-authed ops mirroring the in-band Channel tool's
  // publish/subscribe/peek/ack. Two URL families behind the
  // `scope` field:
  //   - scope: "global" → POST /v1/_channels/{name}/{op} (admin)
  //   - scope: "user"   → POST /v1/users/{userId}/channels/{name}/{op}
  //
  // The same operator bearer token guards both surfaces; the per-user
  // URL embeds the user_id in the path so a caller can't forge a
  // different user_id by lying in the body.
  //
  // Subscribe is a SINGLE-ROUND-TRIP long-poll, not an open stream.
  // For continuous delivery, call `subscribeChannel` in a loop (the
  // n8n trigger node's pattern). Auto-commits the cursor on non-empty
  // batches (at-most-once shape) — use `peekChannel` + explicit
  // `ackChannel` for at-least-once semantics.

  /** Publish a JSON payload to an operator-declared channel. Mirrors
   *  the in-band Channel tool's publish op semantics — including
   *  deferred delivery via `deliverAt` (RFC3339Nano).
   *
   *  Errors:
   *  - {@link NotFoundError} (404) when the channel isn't in operator
   *    yaml. The wire `code` is `channel_not_declared`.
   *  - {@link InvalidArgumentError} (400) on invalid scope / payload.
   *  - {@link AuthError} (401) on bearer mismatch. */
  async publishChannel(
    channel: string,
    opts: PublishChannelOptions,
  ): Promise<ChannelPublishResult> {
    const path = channelOpPath(channel, opts.scope, opts.userId, "publish");
    const body: Record<string, unknown> = { payload: opts.payload };
    if (opts.deliverAt) body.deliver_at = opts.deliverAt;
    return postJSON<ChannelPublishResult>(this.ctx, path, body, {
      signal: opts.signal,
    });
  }

  /** Read the next batch of messages from a channel. Single-round-
   *  trip long-poll: returns immediately if messages are present,
   *  otherwise waits up to `waitMs` for a publish. AUTO-COMMITS the
   *  cursor on a non-empty batch.
   *
   *  For at-least-once delivery (crash safety between "loomcycle
   *  returned the batch" and "consumer finished processing"), use
   *  {@link LoomcycleClient.peekChannel} + an explicit
   *  {@link LoomcycleClient.ackChannel} after durable processing. */
  async subscribeChannel(
    channel: string,
    opts: SubscribeChannelOptions,
  ): Promise<ChannelSubscribeResult> {
    const path = channelOpPath(channel, opts.scope, opts.userId, "subscribe");
    const body: Record<string, unknown> = {};
    if (opts.fromCursor !== undefined) body.from_cursor = opts.fromCursor;
    if (opts.maxMessages !== undefined) body.max_messages = opts.maxMessages;
    if (opts.waitMs !== undefined) body.wait_ms = opts.waitMs;
    return postJSON<ChannelSubscribeResult>(this.ctx, path, body, {
      signal: opts.signal,
    });
  }

  /** Non-destructive read — never advances the committed cursor.
   *  Use for at-least-once consumption patterns: peek, process the
   *  batch durably, then `ackChannel` to advance. Multiple consumers
   *  can peek the same channel without disturbing each other. */
  async peekChannel(
    channel: string,
    opts: PeekChannelOptions,
  ): Promise<ChannelPeekResult> {
    let path = channelOpPath(channel, opts.scope, opts.userId, "peek");
    const params: string[] = [];
    if (opts.fromCursor) params.push(`from_cursor=${encodeURIComponent(opts.fromCursor)}`);
    if (opts.maxMessages) params.push(`max_messages=${opts.maxMessages}`);
    if (params.length > 0) path += `?${params.join("&")}`;
    return jsonFetch<ChannelPeekResult>(this.ctx, path, { signal: opts.signal });
  }

  /** Read messages on a workspace's own channel without moving any cursor
   *  (GET /v1/_channels/_workspace/{id}/{name}/peek). `workspaceId` is the
   *  workspace's id from {@link LoomcycleClient.listChannels} (a descriptor's
   *  `workspace.id`), `name` the channel's name in the workspace, `_runtime`
   *  included.
   *
   *  Messages come oldest first; pass `next_cursor` back as `fromCursor` for
   *  the next page. A workspace the caller may not see, a channel it does not
   *  declare and a gone workspace all raise a {@link NotFoundError} (code
   *  `workspace_channel_not_found`). {@link LoomcycleClient.peekChannel} keeps
   *  refusing the stored `_ws/` name. Read-only. */
  async peekWorkspaceChannel(
    workspaceId: string,
    name: string,
    opts: PeekWorkspaceChannelOptions = {},
  ): Promise<WorkspaceChannelPeekResult> {
    let path = `/v1/_channels/_workspace/${encodeURIComponent(workspaceId)}/${encodeURIComponent(name)}/peek`;
    const params: string[] = [];
    if (opts.fromCursor) params.push(`from_cursor=${encodeURIComponent(opts.fromCursor)}`);
    if (opts.maxMessages) params.push(`max_messages=${opts.maxMessages}`);
    if (params.length > 0) path += `?${params.join("&")}`;
    return jsonFetch<WorkspaceChannelPeekResult>(this.ctx, path, { signal: opts.signal });
  }

  /** List the channels a team declares for itself, with each one's
   *  definition and traffic counts (GET /v1/_teamdef/{team}/channels).
   *
   *  A team's own channel is written and read only from inside the team, so
   *  {@link LoomcycleClient.listChannels} never shows it. This is how the
   *  person who runs the team sees it. The team is resolved in the caller's
   *  tenant: an unknown team, or one in another tenant, raises a
   *  {@link NotFoundError} (code `team_not_found`). Read-only. */
  async listTeamChannels(
    team: string,
    opts: ListTeamChannelsOptions = {},
  ): Promise<TeamChannelsResult> {
    let path = `/v1/_teamdef/${encodeURIComponent(team)}/channels`;
    if (opts.tenant) path += `?tenant=${encodeURIComponent(opts.tenant)}`;
    return jsonFetch<TeamChannelsResult>(this.ctx, path, { signal: opts.signal });
  }

  /** Read messages on one of a team's own channels without advancing any
   *  cursor (GET /v1/_teamdef/{team}/channels/{name}/peek). `name` is the
   *  channel's name inside the team (`journal` for `./journal`).
   *
   *  Nothing is consumed: the team still reads every message, and the same
   *  ones come back on the next call. Held messages are not listed;
   *  {@link LoomcycleClient.listTeamChannels} counts them. A name the team
   *  does not declare raises a {@link NotFoundError} (code
   *  `team_channel_not_declared`). {@link LoomcycleClient.peekChannel} keeps
   *  refusing both the stored name and `./name`. */
  async peekTeamChannel(
    team: string,
    name: string,
    opts: PeekTeamChannelOptions = {},
  ): Promise<TeamChannelPeekResult> {
    let path = `/v1/_teamdef/${encodeURIComponent(team)}/channels/${encodeURIComponent(name)}/peek`;
    const params: string[] = [];
    if (opts.userId) params.push(`user_id=${encodeURIComponent(opts.userId)}`);
    if (opts.fromCursor) params.push(`from_cursor=${encodeURIComponent(opts.fromCursor)}`);
    if (opts.maxMessages) params.push(`max_messages=${opts.maxMessages}`);
    if (opts.tenant) params.push(`tenant=${encodeURIComponent(opts.tenant)}`);
    if (params.length > 0) path += `?${params.join("&")}`;
    return jsonFetch<TeamChannelPeekResult>(this.ctx, path, { signal: opts.signal });
  }

  /** Deliver held messages on one of a team's own channels to the team's
   *  readers (POST /v1/_teamdef/{team}/channels/{name}/release).
   *
   *  A channel a team declares with `hold: true` stores every publish and
   *  delivers none until released. This is the operator's side of that
   *  breakpoint: it steps a team whose own states, schedule or webhook write
   *  to a held channel. It delivers only what the team itself wrote; there is
   *  no publish, ack or purge for a team's own channel from outside the team.
   *  Releasing when nothing is held resolves with `released_count: 0`. */
  async releaseTeamChannel(
    team: string,
    name: string,
    opts: ReleaseTeamChannelOptions = {},
  ): Promise<TeamChannelReleaseResult> {
    let path = `/v1/_teamdef/${encodeURIComponent(team)}/channels/${encodeURIComponent(name)}/release`;
    if (opts.tenant) path += `?tenant=${encodeURIComponent(opts.tenant)}`;
    const body: Record<string, unknown> = {};
    if (opts.count !== undefined) body.count = opts.count;
    if (opts.userId !== undefined) body.user_id = opts.userId;
    return postJSON<TeamChannelReleaseResult>(this.ctx, path, body, { signal: opts.signal });
  }

  /** Advance the committed cursor for a (channel, scope, scope_id)
   *  tuple. Cursor must be monotonically forward — older cursors
   *  raise a {@link ConflictError} (HTTP 409, code
   *  `channel_cursor_regression`). */
  async ackChannel(
    channel: string,
    opts: AckChannelOptions,
  ): Promise<ChannelAckResult> {
    const path = channelOpPath(channel, opts.scope, opts.userId, "ack");
    return postJSON<ChannelAckResult>(
      this.ctx,
      path,
      { cursor: opts.cursor },
      { signal: opts.signal },
    );
  }

  // ---- RFC S client twins: fan-in (await) / fan-out (broadcast) ----
  //
  // Multi-channel meta-ops (POST /v1/_channels/_await and /_broadcast).
  // Unlike the per-channel ops above they aren't addressed by name — the
  // whole request is the body — so they don't use channelOpPath. `scope`
  // + `userId` apply to every channel in the set. The complements to the
  // in-band Channel.await / Channel.broadcast tool ops, letting a wire
  // caller join independent producers / ping N workers over the same bus.

  /** Fan IN across `channels`: wait until the `mode` predicate is met
   *  (`any` / `all` / `at_least` N), or `waitMs` elapses. NON-committing
   *  (detection only) — `subscribe`/`ack` exactly what you process. A
   *  timeout is not an error: the result carries `timed_out: true`. */
  async awaitChannels(opts: AwaitChannelsOptions): Promise<ChannelAwaitResult> {
    const body: Record<string, unknown> = { channels: opts.channels };
    if (opts.scope) body.scope = opts.scope;
    if (opts.userId) body.scope_id = opts.userId;
    if (opts.mode) body.mode = opts.mode;
    if (opts.n !== undefined) body.n = opts.n;
    if (opts.fromCursor !== undefined) body.from_cursor = opts.fromCursor;
    if (opts.maxMessages !== undefined) body.max_messages = opts.maxMessages;
    if (opts.waitMs !== undefined) body.wait_ms = opts.waitMs;
    return postJSON<ChannelAwaitResult>(this.ctx, "/v1/_channels/_await", body, {
      signal: opts.signal,
    });
  }

  /** Fan OUT: publish the same `payload` to every channel in `channels`,
   *  in one call. Atomic at the declare pre-flight — one undeclared
   *  channel rejects the whole call ({@link NotFoundError}, code
   *  `channel_not_declared`) with nothing published. A per-channel write
   *  fault after that is reported in that channel's `results` entry while
   *  the successful publishes stand. */
  async broadcastChannels(
    opts: BroadcastChannelsOptions,
  ): Promise<ChannelBroadcastResult> {
    const body: Record<string, unknown> = {
      channels: opts.channels,
      payload: opts.payload,
    };
    if (opts.scope) body.scope = opts.scope;
    if (opts.userId) body.scope_id = opts.userId;
    if (opts.deliverAt) body.deliver_at = opts.deliverAt;
    return postJSON<ChannelBroadcastResult>(
      this.ctx,
      "/v1/_channels/_broadcast",
      body,
      { signal: opts.signal },
    );
  }

  // ---- v0.11.5 Channel admin CRUD ----
  //
  // Three bearer-authed ops that mutate the runtime-substrate
  // channel registry. yaml-declared channels are immutable from
  // this surface — the server refuses with HTTP 409 + wire `code`
  // `channel_yaml_immutable`. The TS adapter surfaces that as a
  // {@link LoomcycleError} with status 409.

  /** Create a new runtime-substrate channel. Refuses with HTTP 409
   *  when the name matches a yaml-declared channel (code
   *  `channel_yaml_immutable`) or an existing runtime channel
   *  (code `channel_name_in_use`). */
  async createChannel(opts: CreateChannelOptions): Promise<ChannelDescriptor> {
    const body: Record<string, unknown> = { name: opts.name };
    if (opts.description !== undefined) body.description = opts.description;
    if (opts.scope !== undefined) body.scope = opts.scope;
    if (opts.semantic !== undefined) body.semantic = opts.semantic;
    if (opts.default_ttl !== undefined) body.default_ttl = opts.default_ttl;
    if (opts.max_messages !== undefined) body.max_messages = opts.max_messages;
    if (opts.publisher !== undefined) body.publisher = opts.publisher;
    if (opts.period !== undefined) body.period = opts.period;
    if (opts.hold !== undefined) body.hold = opts.hold;
    if (opts.hooks !== undefined) body.hooks = opts.hooks;
    if (opts.webhooks !== undefined) body.webhooks = opts.webhooks;
    return postJSON<ChannelDescriptor>(this.ctx, "/v1/_channels", body, {
      signal: opts.signal,
    });
  }

  /** Partially update a runtime-substrate channel. Nil-valued fields
   *  in `opts` leave the corresponding attribute unchanged. Refuses
   *  yaml-declared channels with HTTP 409. */
  async updateChannel(
    name: string,
    opts: UpdateChannelOptions,
  ): Promise<ChannelDescriptor> {
    const body: Record<string, unknown> = {};
    if (opts.description !== undefined) body.description = opts.description;
    if (opts.default_ttl !== undefined) body.default_ttl = opts.default_ttl;
    if (opts.max_messages !== undefined) body.max_messages = opts.max_messages;
    if (opts.semantic !== undefined) body.semantic = opts.semantic;
    if (opts.hold !== undefined) body.hold = opts.hold;
    if (opts.hooks !== undefined) body.hooks = opts.hooks;
    if (opts.webhooks !== undefined) body.webhooks = opts.webhooks;
    return patchJSON<ChannelDescriptor>(
      this.ctx,
      `/v1/_channels/${encodeURIComponent(name)}`,
      body,
      { signal: opts.signal },
    );
  }

  /** Delete a runtime-substrate channel + cascade its persisted
   *  messages + cursors. yaml-declared channels refuse with HTTP 409.
   *  Idempotent: deleting a non-existent runtime channel returns a
   *  {@link NotFoundError} so the caller can distinguish that case. */
  async deleteChannel(
    name: string,
    opts?: { signal?: AbortSignal },
  ): Promise<void> {
    return deleteRequest(
      this.ctx,
      `/v1/_channels/${encodeURIComponent(name)}`,
      opts,
    );
  }

  /** Clear all buffered messages on a channel WITHOUT removing its
   *  definition or subscriber cursors. Unlike {@link deleteChannel} this
   *  is allowed on yaml-declared channels too — draining a yaml channel
   *  that filled with test traffic was the F20 pain it solves. Returns
   *  the channel name + the number of messages cleared. Unknown channels
   *  reject with a {@link NotFoundError}. */
  async purgeChannel(
    name: string,
    opts?: { signal?: AbortSignal },
  ): Promise<ChannelPurgeResult> {
    return postJSON<ChannelPurgeResult>(
      this.ctx,
      `/v1/_channels/${encodeURIComponent(name)}/purge`,
      {},
      { signal: opts?.signal },
    );
  }

  /** Hand the oldest `count` (default 1) messages held on a `hold:`
   *  channel to its subscribers. Allowed on yaml-declared channels —
   *  releasing moves messages, it does not mutate the definition.
   *  Releasing a channel with nothing held reports zero rather than
   *  failing. */
  async releaseChannel(
    name: string,
    opts?: ReleaseChannelOptions,
  ): Promise<ChannelReleaseResult> {
    const body: Record<string, unknown> = {};
    if (opts?.count !== undefined) body.count = opts.count;
    if (opts?.scope !== undefined) body.scope = opts.scope;
    if (opts?.scope_id !== undefined) body.scope_id = opts.scope_id;
    return postJSON<ChannelReleaseResult>(
      this.ctx,
      `/v1/_channels/${encodeURIComponent(name)}/release`,
      body,
      { signal: opts?.signal },
    );
  }

  // ---- v0.11.5 Memory entry admin CRUD ----

  /** Idempotently upsert one memory entry by full (scope, scope_id,
   *  key) identifier. PUT semantics — re-writes overwrite the value.
   *  Optional embed flag triggers a synchronous embed via the
   *  operator-configured embedder. */
  async setMemoryEntry(
    scope: string,
    scopeID: string,
    key: string,
    opts: SetMemoryEntryOptions,
  ): Promise<SetMemoryEntryResponse> {
    const body: Record<string, unknown> = { value: opts.value };
    if (opts.embed !== undefined) body.embed = opts.embed;
    if (opts.ttl_seconds !== undefined) body.ttl_seconds = opts.ttl_seconds;
    const qs = LoomcycleClient.memoryFocusQuery(opts.tenant).toString();
    return putJSON<SetMemoryEntryResponse>(
      this.ctx,
      `/v1/_memory/scopes/${encodeURIComponent(scope)}/${encodeURIComponent(scopeID)}/keys/${encodeURIComponent(key)}${qs ? "?" + qs : ""}`,
      body,
      { signal: opts.signal },
    );
  }

  /** Delete one memory entry by (scope, scope_id, key). Idempotent:
   *  deleting a missing row is a non-error per the in-band Memory
   *  tool's semantics — both surfaces return 204. */
  async deleteMemoryEntry(
    scope: string,
    scopeID: string,
    key: string,
    opts?: { tenant?: string; signal?: AbortSignal },
  ): Promise<void> {
    const qs = LoomcycleClient.memoryFocusQuery(opts?.tenant).toString();
    return deleteRequest(
      this.ctx,
      `/v1/_memory/scopes/${encodeURIComponent(scope)}/${encodeURIComponent(scopeID)}/keys/${encodeURIComponent(key)}${qs ? "?" + qs : ""}`,
      opts,
    );
  }

  /** Subscribe to run state transitions for one user_id via SSE.
   *  Yields one `{ kind: "open", ... }` item first (confirms the
   *  connection is live), then one `{ kind: "event", ... }` per
   *  matching state transition until the stream closes.
   *
   *  The stream stays open for at most 30 minutes (server-enforced).
   *  Callers running indefinitely should reconnect on close.
   *
   *  Errors during the stream throw — they do NOT surface as items.
   *  Pass an AbortSignal to terminate cleanly from the consumer side.
   *
   *  v1.78.0 — `walkId` is a SERVER-side filter: only the runs one team
   *  walk spawned. A walk's own run_id IS its walk id, so a caller that
   *  started a team with `mode: "detach"` passes back the handle it already
   *  holds and gets a live view of that workflow's agents:
   *
   *  ```ts
   *  const { run_id } = await client.runTeam({ name: "triage", mode: "detach" });
   *  for await (const item of client.streamUserRunStates(userId, { walkId: run_id })) {
   *    if (item.kind === "event") place(item.payload.parent_context?.wave_index);
   *  }
   *  ```
   *
   *  v0.9.x options:
   *  - `parentAgentId` — client-side filter: only `kind: "event"`
   *    items whose payload's `parent_agent_id` matches are yielded.
   *    The server still streams every matching event; the adapter
   *    filters before yielding. Empty/omitted = no filter.
   *  - `debug` — when true, an additional `{ kind: "close", payload:
   *    { reason } }` item is yielded when the stream ends (EOF,
   *    abort, or pre-yield error). Useful for n8n nodes that surface
   *    "stream re-opened / closed" log entries without inferring
   *    from timing. Default false. */
  async *streamUserRunStates(
    userId: string,
    opts?: StreamUserRunStatesOptions,
  ): AsyncIterable<RunStateStreamItem> {
    const params = new URLSearchParams();
    if (opts?.statuses && opts.statuses.length > 0) {
      params.set("status", opts.statuses.join(","));
    }
    if (opts?.agent) {
      params.set("agent", opts.agent);
    }
    if (opts?.walkId) {
      params.set("walk_id", opts.walkId);
    }
    if (opts?.parentRunId) {
      params.set("parent_run_id", opts.parentRunId);
    }
    for (const [name, value] of Object.entries(opts?.labels ?? {})) params.append("label", `${name}:${value}`);
    const qs = params.toString();
    const path =
      `/v1/users/${encodeURIComponent(userId)}/agents/stream` +
      (qs ? `?${qs}` : "");

    const body = await this.openRunStateStream(path, "streamUserRunStates", opts?.signal);

    const parentFilter = opts?.parentAgentId ?? "";
    const debug = opts?.debug === true;

    let closeReason = "eof";
    try {
      for await (const item of parseRunStateSSE(body.getReader())) {
        if (item.kind === "gap") continue; // streamWalks only
        // Client-side parent_agent_id filter. Pre-v1 the server has no
        // ?parent_agent_id= query param; n8n-style consumers that need
        // a narrow view get a smaller iterator at the cost of
        // unchanged server load. See StreamUserRunStatesOptions for
        // the trade-off note.
        if (
          parentFilter !== "" &&
          item.kind === "event" &&
          item.payload.parent_agent_id !== parentFilter
        ) {
          continue;
        }
        yield item as RunStateStreamItem;
      }
    } catch (e) {
      closeReason =
        e && typeof e === "object" && "name" in e
          ? String((e as { name: string }).name)
          : "error";
      if (debug) {
        yield { kind: "close", payload: { reason: closeReason } };
      }
      throw e;
    }
    if (debug) {
      yield { kind: "close", payload: { reason: closeReason } };
    }
  }

  /** Watch many team walks at once: every transition of a matching walk's own
   *  run and of the runs in it, for the walks you may read (as
   *  {@link LoomcycleClient.listWalks} decides it). Mirrors
   *  `GET /v1/walks/stream`.
   *
   *  Open the stream first and list when `open` arrives: nothing falls between.
   *  List again on `gap`, and after a reconnect (the server closes the stream
   *  after 30 minutes).
   *
   *  ```ts
   *  for await (const item of client.streamWalks({ labels: { project: "p-17" }, walksOnly: true })) {
   *    if (item.kind === "event") update(item.payload);
   *    else reload(await client.listWalks({ labels: { project: "p-17" } })); // open, gap
   *  }
   *  ``` */
  async *streamWalks(opts?: StreamWalksOptions): AsyncIterable<WalkStreamItem> {
    const params = new URLSearchParams();
    for (const [name, value] of Object.entries(opts?.labels ?? {})) params.append("label", `${name}:${value}`);
    if (opts?.team) params.set("team", opts.team);
    if (opts?.walksOnly) params.set("walks_only", "true");
    if (opts?.tenant) params.set("tenant", opts.tenant);
    const qs = params.toString();
    const body = await this.openRunStateStream(`/v1/walks/stream${qs ? `?${qs}` : ""}`, "streamWalks", opts?.signal);
    for await (const item of parseRunStateSSE(body.getReader())) yield item as WalkStreamItem;
  }

  private async openRunStateStream(path: string, method: string, signal?: AbortSignal): Promise<ReadableStream<Uint8Array>> {
    const headers: Record<string, string> = { Accept: "text/event-stream" };
    if (this.ctx.authToken) headers.Authorization = `Bearer ${this.ctx.authToken}`;
    const resp = await this.ctx.fetchImpl(this.ctx.baseUrl + path, { method: "GET", headers, signal });
    if (!resp.ok) await raiseFromResponse(resp);
    if (!resp.body) throw new Error(`loomcycle: ${method} response has no body`);
    return resp.body;
  }

  /** Tail the caller's tenant's MEMORY change feed (RFC CD Part C) — one
   *  value-free coordinate per `memory.set` / `memory.delete` /
   *  `memory.scope_deleted`. Mirrors `GET /v1/_memory/changes?since=<seq>`.
   *
   *  The first item is always `{ kind: "feed", payload: ChangeFeedStatus }`,
   *  then one `{ kind: "change", payload: MemoryChange }` per change, oldest
   *  first. Pull the current value through the data API; the feed never
   *  carries it.
   *
   *  - The feed is EMPTY unless the server runs with
   *    `LOOMCYCLE_MEMORY_CHANGES_ENABLED`. The stream still opens and idles,
   *    so read `payload.enabled` on the feed frame instead of waiting.
   *  - Scope is the caller's OWN tenant; there is no cross-tenant feed.
   *  - Needs `substrate:tenant` (or admin). A tenant MEMBER's token is refused
   *    — the feed exposes the tenant's write pattern, which is operator
   *    observability, not member data.
   *  - To resume after a disconnect, persist the last `payload.seq` you
   *    processed and pass it back as `since`. A cursor older than the
   *    server's change retention resumes past the pruned gap without saying
   *    so.
   *  - A `{ kind: "error", payload: ChangeFeedError }` item means the server
   *    could not read its change log. It is NOT fatal and iteration
   *    continues: the server retries with backoff without advancing its
   *    cursor, so changes resume after recovery with no gap. One item per
   *    failure streak.
   *  - The stream has no end of its own: iteration ends when the server
   *    closes it (shutdown — reconnect with `since`) or throws an
   *    `AbortError` when `signal` aborts. */
  async *streamMemoryChanges(
    opts?: StreamChangesOptions,
  ): AsyncIterable<ChangeFeedFrame> {
    yield* this.streamChangeFeed("/v1/_memory/changes", opts);
  }

  /** Tail the caller's tenant's DOCUMENT change feed (RFC CD Part C) — one
   *  coordinate per `document.chunk.updated` / `document.chunk.deleted`,
   *  naming the `chunk_id`. Mirrors `GET /v1/_document/changes?since=<seq>`.
   *  Same frames, scope, auth and resume contract as
   *  {@link LoomcycleClient.streamMemoryChanges}; a reader wanting both
   *  families opens both. */
  async *streamDocumentChanges(
    opts?: StreamChangesOptions,
  ): AsyncIterable<ChangeFeedFrame> {
    yield* this.streamChangeFeed("/v1/_document/changes", opts);
  }

  /** Watch one scope's DOCUMENTS change, as a reader (RFC FV). Mirrors
   *  `GET /v1/_document/feed?scope=user|tenant[&scope_id=…][&tenant=…]`.
   *
   *  Unlike {@link LoomcycleClient.streamDocumentChanges} (the operator's
   *  tenant-wide feed) this is open to a tenant MEMBER, gated like
   *  {@link LoomcycleClient.document}: it names only documents the caller can
   *  list, in the one scope it asked for.
   *
   *  - The first item is `{ kind: "feed" }`; `payload.enabled === false` means
   *    the server captures no changes — reload on a timer instead of waiting.
   *  - Then one `{ kind: "change" }` per change. Changes of one type to one
   *    document inside one server poll arrive as one.
   *  - There is NO cursor and no resume: the stream starts now. After any
   *    disconnect, reload your view and open a new stream.
   *  - A `{ kind: "error" }` with code `store_unavailable` is non-fatal;
   *    `access_unavailable`, `credential_revoked` and `credential_expired`
   *    close the stream — reload and reconnect with a valid credential.
   *  - The server re-authenticates the stream every 30 s: a revoked grant
   *    stops that document's changes, and a revoked token ends the stream,
   *    within that window; a token's expiry ends it on time.
   *  - At most 4 streams per principal; one more is refused with a 429 — a `BackpressureError` with
   *    code `too_many_streams`, not retryable until you close a stream.
   *  - Iteration ends when the server closes the stream, or throws an
   *    `AbortError` when `signal` aborts. */
  async *documentFeed(opts: DocumentFeedOptions): AsyncIterable<DocumentFeedFrame> {
    if (opts.scope !== "user" && opts.scope !== "tenant") {
      throw new Error(
        `loomcycle: documentFeed scope must be "user" or "tenant", got ${String(opts.scope)}`,
      );
    }
    const q = new URLSearchParams({ scope: opts.scope, ...browseQuery(opts) });
    for await (const ev of this.streamSSEGet(`/v1/_document/feed?${q.toString()}`, opts.signal)) {
      const frame = toDocumentFeedFrame(ev as unknown as Record<string, unknown>);
      if (frame) yield frame;
    }
  }

  private async *streamChangeFeed(
    path: string,
    opts?: StreamChangesOptions,
  ): AsyncIterable<ChangeFeedFrame> {
    const since = opts?.since;
    // The server reads an unparseable or negative `since` as 0 rather than
    // refusing it, which replays every retained change — a resume bug that
    // would look like a burst of activity. Refuse it here instead.
    if (since !== undefined && !(Number.isSafeInteger(since) && since >= 0)) {
      throw new Error(
        `loomcycle: change feed "since" must be a non-negative integer, got ${String(since)}`,
      );
    }
    const q = since ? `?since=${since}` : "";
    for await (const ev of this.streamSSEGet(path + q, opts?.signal)) {
      const frame = toChangeFeedFrame(ev as unknown as Record<string, unknown>);
      if (frame) yield frame;
    }
  }

  /** List credential METADATA for a scope (RFC AR) — never a secret value.
   *  `user` = your own subject's tokens (per-user, e.g. a personal Telegram bot
   *  token); `tenant` = shared across the tenant (operator authority). RFC CN: a
   *  user token may only address `user`; `tenant` requires substrate:tenant.
   *  Mirrors `POST /v1/_credentialdef {op:list}`.
   *
   *  `scope_id` (with scope `user` or `agent`) lists the credentials an
   *  operator placed for that user or agent (RFC ID part B); `tenant` is an
   *  admin's, naming another tenant. Outside a run only. */
  async listCredentials(
    scope: CredentialScope,
    opts?: { signal?: AbortSignal; scope_id?: string; tenant?: string },
  ): Promise<CredentialListResponse> {
    const body: Record<string, unknown> = { op: "list", scope };
    if (opts?.scope_id !== undefined) body.scope_id = opts.scope_id;
    if (opts?.tenant !== undefined) body.tenant = opts.tenant;
    return postJSON<CredentialListResponse>(
      this.ctx,
      "/v1/_credentialdef",
      body,
      opts,
    );
  }

  /** Store or rotate a credential (RFC AR). The plaintext `value` is write-only:
   *  the server encrypts it, masks it from the transcript, and never returns it.
   *  Returns the stored row's metadata. Mirrors `POST /v1/_credentialdef {op:create}`.
   *
   *  `allowed_urls` restricts where the value may be sent: https URLs, each
   *  covering itself and everything under it. `[]` stores a value that is
   *  sent nowhere. Leave it out for no restriction, or, when the credential
   *  already exists, to keep the list it has. A restricted credential is used
   *  only where the destination is known and covered (an MCP server's or a
   *  hook's header, a remote peer's key, a git source), never as a provider
   *  key.
   *
   *  `username` is the user name sent with the value where a destination
   *  takes one (HTTP basic auth for a git source). Leave it out to keep the
   *  stored one; `""` removes it.
   *
   *  `expires_at` is an RFC3339 timestamp (`"2026-12-31T00:00:00Z"`) stored
   *  with the credential and reported back in its metadata; any other format
   *  is refused. `backend` is where the value is kept: `"inline"` (encrypted
   *  in loomcycle's own store, the default) is the only one accepted.
   *
   *  `scope_id` places the credential for a named user (scope `user`) or
   *  agent (scope `agent`) — an operator's call outside a run (RFC ID part
   *  B); `allowed_urls` is then required, and `tenant` names another tenant
   *  (admin only). The result carries `placed_by`.
   *
   *  `lend_to` (scope `agent` only, RFC IK) names the child agents (names or
   *  `/`-globs) the agent lends this secret to: in a run with no person
   *  behind it, a child the agent starts and its `spawn:` list allows
   *  resolves it from the agent's scope. Leave it out to keep the stored
   *  list; `[]` lends it to no one. */
  async createCredential(
    input: {
      scope: CredentialScope;
      scope_id?: string;
      tenant?: string;
      name: string;
      value: string;
      allowed_urls?: string[];
      username?: string;
      lend_to?: string[];
      expires_at?: string;
      backend?: "inline";
    },
    opts?: { signal?: AbortSignal },
  ): Promise<CredentialMeta> {
    return postJSON<CredentialMeta>(
      this.ctx,
      "/v1/_credentialdef",
      { op: "create", ...input },
      opts,
    );
  }

  /** Read ONE credential's metadata (RFC AR) — never its value. Answers
   *  whether a name is stored, and its `allowed_urls` / `username` /
   *  `expires_at`, without listing the whole scope. An absent name raises
   *  {@link SubstrateToolRefusedError}. Mirrors
   *  `POST /v1/_credentialdef {op:get}`. */
  async getCredential(
    input: { scope: CredentialScope; name: string },
    opts?: { signal?: AbortSignal },
  ): Promise<CredentialMeta> {
    return postJSON<CredentialMeta>(
      this.ctx,
      "/v1/_credentialdef",
      { op: "get", ...input },
      opts,
    );
  }

  /** Change which child agents an agent-scope credential is lent to (RFC
   *  IK), without sending its value. `[]` lends it to no one. The agent
   *  changes its own credential's; one an operator placed for the agent is
   *  changed only by its placer, outside a run, naming the agent with
   *  `scope_id`. Returns the credential's metadata. Mirrors
   *  `POST /v1/_credentialdef {op:set_lend_to}`. */
  async setCredentialLendTo(
    input: { name: string; lend_to: string[]; scope_id?: string; tenant?: string },
    opts?: { signal?: AbortSignal },
  ): Promise<CredentialMeta> {
    return postJSON<CredentialMeta>(
      this.ctx,
      "/v1/_credentialdef",
      { op: "set_lend_to", scope: "agent", ...input },
      opts,
    );
  }

  /** Delete a credential (RFC AR). Anything referencing `$cred:<name>` at that
   *  scope stops resolving. Mirrors `POST /v1/_credentialdef {op:delete}`.
   *  `scope_id` (and an admin's `tenant`) deletes a credential the caller
   *  placed for that user or agent (RFC ID part B). */
  async deleteCredential(
    input: { scope: CredentialScope; name: string; scope_id?: string; tenant?: string },
    opts?: { signal?: AbortSignal },
  ): Promise<{ name: string; scope: string; deleted: boolean }> {
    return postJSON(
      this.ctx,
      "/v1/_credentialdef",
      { op: "delete", ...input },
      opts,
    );
  }

  // ── OAuth credentials ────────────────────────────────────────────────────
  //
  // An OAuth credential holds a connection to an OAuth-protected server (an
  // MCP server, say): its owner connects it once by approving a code in a
  // browser, and loomcycle refreshes the access token itself wherever config
  // names it as `$oauth:<name>`. None of these calls returns a token, a
  // refresh token or the device code. They are made outside a run. Scope
  // `user` is the caller's own; `tenant` needs `substrate:tenant`. Read one
  // with `getCredential`, delete one (its grant is revoked first, best
  // effort) with `deleteCredential`. All post to `POST /v1/_credentialdef`.

  /** Create an OAuth credential for the protected resource `oauth.resource`
   *  (an https URL). It starts as `pending_connect`; connect it with
   *  {@link oauthConnectStart}. Create-only: to change it, delete and create
   *  it again. `allowed_urls` defaults to `[resource]`. Mirrors
   *  `{op:create, usage:"oauth"}`. */
  async createOAuthCredential(
    input: {
      scope: CredentialScope;
      name: string;
      oauth: OAuthCredentialConfig;
      allowed_urls?: string[];
    },
    opts?: { signal?: AbortSignal },
  ): Promise<CredentialMeta> {
    return postJSON<CredentialMeta>(
      this.ctx,
      "/v1/_credentialdef",
      { op: "create", usage: "oauth", ...input },
      opts,
    );
  }

  /** Start connecting an OAuth credential. The answer's `flow` says how:
   *  `"device"`, show the person `verification_uri` (or
   *  `verification_uri_complete`) and `user_code`, and poll
   *  {@link oauthConnectStatus} every `interval` seconds; `"code"` (RFC IM,
   *  the default for a static client), open `authorization_url` in a browser
   *  signed in to the loomcycle Web UI as the caller, approve, confirm on
   *  loomcycle's page, and poll the status until `oauth.state` is
   *  `connected`, or until `expires_in` passes. `flow` asks for one; it must
   *  agree with a flow the credential's config fixes. A code flow needs a
   *  caller with a principal (a token), since only that person's Web UI
   *  session completes it. A second start supersedes the first, and on a
   *  connected credential drops the current grant until the new one is
   *  approved. Mirrors `{op:oauth_connect_start}`. */
  async oauthConnectStart(
    input: { scope: CredentialScope; name: string; flow?: OAuthConnectFlow },
    opts?: { signal?: AbortSignal },
  ): Promise<OAuthConnectStart> {
    return postJSON<OAuthConnectStart>(
      this.ctx,
      "/v1/_credentialdef",
      { op: "oauth_connect_start", ...input },
      opts,
    );
  }

  /** An OAuth credential's state (`oauth.state`), the account it is
   *  connected as, when its access token expires and the last error. A
   *  check also finishes a connect the server lost track of across a
   *  restart. Mirrors `{op:oauth_connect_status}`. */
  async oauthConnectStatus(
    input: { scope: CredentialScope; name: string },
    opts?: { signal?: AbortSignal },
  ): Promise<CredentialMeta> {
    return postJSON<CredentialMeta>(
      this.ctx,
      "/v1/_credentialdef",
      { op: "oauth_connect_status", ...input },
      opts,
    );
  }

  /** Disconnect an OAuth credential: revoke the grant at the server (best
   *  effort) and clear it here; `oauth.state` becomes `revoked`. The
   *  credential and its client registration stay, ready for the next
   *  {@link oauthConnectStart}. Mirrors `{op:oauth_disconnect}`. */
  async oauthDisconnect(
    input: { scope: CredentialScope; name: string },
    opts?: { signal?: AbortSignal },
  ): Promise<CredentialMeta> {
    return postJSON<CredentialMeta>(
      this.ctx,
      "/v1/_credentialdef",
      { op: "oauth_disconnect", ...input },
      opts,
    );
  }

  // ── Crypto keys (RFC EP) ─────────────────────────────────────────────────
  //
  // A crypto key is a credential with usage "crypto": a key type fixed at
  // creation, numbered versions, and a min_version below which versions are
  // retired. Its material is never returned by any of these calls; the Crypto
  // tool (`crypto()` here, or an agent's Crypto tool) uses it by name. Each
  // returns the key's metadata (`CredentialMeta` with `usage`, `key_type`,
  // `versions`, `current_version`, `min_version`). Delete a key with
  // `deleteCredential` once every version is retired (min_version raised to
  // current+1). All post to `POST /v1/_credentialdef`.

  /** Make a new crypto key nobody ever sees: the server generates the
   *  material. Version 1 is current. Mirrors `{op:generate}`. A name another
   *  reachable scope already uses for a crypto key is refused
   *  ({@link SubstrateToolRefusedError}), since a bare name would then be
   *  ambiguous. */
  async generateCryptoKey(
    input: { scope: CredentialScope; name: string; key_type: CryptoKeyType; expires_at?: string },
    opts?: { signal?: AbortSignal },
  ): Promise<CredentialMeta> {
    return postJSON<CredentialMeta>(
      this.ctx,
      "/v1/_credentialdef",
      { op: "generate", ...input },
      opts,
    );
  }

  /** Store key material you already have as a crypto key (version 1). `value`
   *  is write-only: masked from the transcript, never returned. Use this to
   *  bring in an existing key; to move a key from another loomcycle
   *  deployment use {@link importCryptoKey}. Mirrors
   *  `{op:create, usage:"crypto"}`. */
  async createCryptoKey(
    input: {
      scope: CredentialScope;
      name: string;
      key_type: CryptoKeyType;
      value: string;
      key_encoding?: CryptoKeyEncoding;
      expires_at?: string;
    },
    opts?: { signal?: AbortSignal },
  ): Promise<CredentialMeta> {
    return postJSON<CredentialMeta>(
      this.ctx,
      "/v1/_credentialdef",
      { op: "create", usage: "crypto", ...input },
      opts,
    );
  }

  /** Reference a key held in an external KMS (Vault Transit, AWS KMS or
   *  Google Cloud KMS) as a crypto key: loomcycle stores only where the key
   *  is, and every Crypto op on it is a call to the KMS. The server asks the
   *  KMS that the key exists, is enabled and is of `key_type` before storing
   *  it. Rotate and retire such a key in the KMS; deleting it removes only
   *  the reference. Mirrors `{op:create, usage:"crypto", backend, external}`. */
  async createKmsCryptoKey(
    input: {
      scope: CredentialScope;
      name: string;
      key_type: CryptoKeyType;
      external: CryptoKeyExternal;
      expires_at?: string;
    },
    opts?: { signal?: AbortSignal },
  ): Promise<CredentialMeta> {
    const { backend, ...external } = input.external;
    return postJSON<CredentialMeta>(
      this.ctx,
      "/v1/_credentialdef",
      { op: "create", usage: "crypto", ...input, backend, external },
      opts,
    );
  }

  /** Add a new version and make it current. Without `value` the server
   *  generates it; with one, it is the new version's material (write-only).
   *  Older versions keep decrypting and verifying until `min_version` passes
   *  them; `rewrap` moves ciphertexts to the new version. Mirrors
   *  `{op:rotate}`. */
  async rotateCryptoKey(
    input: { scope: CredentialScope; name: string; value?: string; key_encoding?: CryptoKeyEncoding },
    opts?: { signal?: AbortSignal },
  ): Promise<CredentialMeta> {
    return postJSON<CredentialMeta>(
      this.ctx,
      "/v1/_credentialdef",
      { op: "rotate", ...input },
      opts,
    );
  }

  /** Retire every version below `min_version`: nothing decrypts or verifies
   *  with them any more, and only they can be deleted. It only goes up, and
   *  at most to current+1 (which retires every version — the step before
   *  deleting the key). A lower value, or one past current+1, is refused
   *  ({@link SubstrateToolRefusedError}). Mirrors `{op:set_min_version}`. */
  async setCryptoKeyMinVersion(
    input: { scope: CredentialScope; name: string; min_version: number },
    opts?: { signal?: AbortSignal },
  ): Promise<CredentialMeta> {
    return postJSON<CredentialMeta>(
      this.ctx,
      "/v1/_credentialdef",
      { op: "set_min_version", ...input },
      opts,
    );
  }

  /** Delete one retired version (below `min_version`) and its material. A
   *  version still in use is refused ({@link SubstrateToolRefusedError}).
   *  Mirrors `{op:delete_version}`. */
  async deleteCryptoKeyVersion(
    input: { scope: CredentialScope; name: string; version: number },
    opts?: { signal?: AbortSignal },
  ): Promise<CredentialMeta> {
    return postJSON<CredentialMeta>(
      this.ctx,
      "/v1/_credentialdef",
      { op: "delete_version", ...input },
      opts,
    );
  }

  /** Export a crypto key, every version of it, encrypted under `passphrase`
   *  (at least 16 characters), to move it to another deployment with
   *  {@link importCryptoKey}. The blob plus the passphrase IS the key: keep
   *  them apart. Admin only (the legacy token, `substrate:admin`, or open
   *  mode) and only outside a run; anyone else is refused
   *  ({@link SubstrateToolRefusedError}). Mirrors `{op:export_key}`. */
  async exportCryptoKey(
    input: { scope: CredentialScope; name: string; passphrase: string },
    opts?: { signal?: AbortSignal },
  ): Promise<CryptoKeyExport> {
    return postJSON<CryptoKeyExport>(
      this.ctx,
      "/v1/_credentialdef",
      { op: "export_key", ...input },
      opts,
    );
  }

  /** Import what {@link exportCryptoKey} returned on another deployment, with
   *  the passphrase it was exported with, into `scope`. `name` must be the
   *  name it was exported under (the blob is bound to it); the server
   *  refuses another. Versions and `min_version` come with it. Admin only
   *  and outside a run, like export. Mirrors `{op:import_key}`. */
  async importCryptoKey(
    input: { scope: CredentialScope; name: string; blob: string; passphrase: string },
    opts?: { signal?: AbortSignal },
  ): Promise<CredentialMeta> {
    return postJSON<CredentialMeta>(
      this.ctx,
      "/v1/_credentialdef",
      { op: "import_key", ...input },
      opts,
    );
  }

  /** Run one Crypto-tool operation outside any run (`POST /v1/_crypto`, RFC
   *  EP): encrypt / decrypt / rewrap / mac / verify_mac / sign / verify /
   *  public_key / totp with a key the runtime holds, or hash / random with
   *  none. The return type follows `op`. Key material never leaves the
   *  server.
   *
   *  Keys reachable: the token's tenant's and its own subject's user keys
   *  (agent keys belong to their agent's runs, and there are no `run`
   *  credentials outside a run). An admin may pass `tenant` to use another
   *  tenant's keys (and then no user keys). A ciphertext sealed here
   *  decrypts in that tenant's runs, and the reverse.
   *
   *  Needs `substrate:tenant`; a tenant member's or run token gets a 403. A
   *  refusal (a wrong key name, a key type that does not do the op, a failed
   *  decrypt — which never says why) raises {@link SubstrateToolRefusedError};
   *  each call takes one from the token's run-start rate, and a spent rate
   *  raises {@link RateLimitedError} with the server's `retryAfterMs`. */
  async crypto<R extends CryptoRequest>(
    input: R,
    opts?: { signal?: AbortSignal },
  ): Promise<CryptoResultByOp[R["op"]]> {
    return postJSON<CryptoResultByOp[R["op"]]>(this.ctx, "/v1/_crypto", input, opts);
  }

  // ── Workspace pages (RFC GW §5.3, RFC HI) ────────────────────────────────
  //
  // A page an agent showed with `Workspace op=expose` (the `surface` event
  // carries its `exposure_id`). Each call answers the page's own user only:
  // an unknown id, another user's page and (except getExposure) a closed
  // page all raise the same 404. The lease and frame calls need the bearer
  // in the Authorization header, which this client always sends; a request
  // a Web UI cookie signs gets 401 `bearer_required`.

  /** A page's state, live or closed (a closed page is kept 24 hours, with
   *  its `closed_reason`). Reading it is not a use of the page: it moves no
   *  idle deadline. The owner of a persistent surface also reads the
   *  `persistent` listing's fields, `starter_state` included. Mirrors
   *  `GET /v1/workspaces/exposures/{id}`. */
  async getExposure(id: string, opts?: { signal?: AbortSignal }): Promise<ExposureState> {
    return jsonFetch<ExposureState>(
      this.ctx,
      `/v1/workspaces/exposures/${encodeURIComponent(id)}`,
      opts,
    );
  }

  /** The caller's live pages. Mirrors `GET /v1/workspaces/exposures`.
   *
   *  With `shared: true`, instead the live surfaces other people shared with
   *  the caller (RFC IH §6.3), each with the caller's `role`, the `owner`'s
   *  subject and the opening `agent`. With `persistent: true`, the caller's
   *  own persistent surfaces, live or parked (RFC IH §6.13), each with
   *  `owner_state`, `on_event`, `parked_since`, `queued_events` and, for
   *  `on_event: start`, `starter_state` (with `starter_reason` and
   *  `starter_fix` when a member's event would start nothing). The two are
   *  separate listings: pass at most one. */
  async listExposures(opts?: {
    shared?: boolean;
    persistent?: boolean;
    signal?: AbortSignal;
  }): Promise<ExposureState[]> {
    if (opts?.shared && opts?.persistent) {
      throw new TypeError("listExposures: pass shared or persistent, not both");
    }
    let path = "/v1/workspaces/exposures";
    if (opts?.shared) path += "?shared=true";
    else if (opts?.persistent) path += "?persistent=true";
    const resp = await jsonFetch<ExposureList>(this.ctx, path, signalOpts(opts));
    return resp.exposures ?? [];
  }

  // ── Shared and persistent surfaces (RFC IH) ──────────────────────────────
  //
  // A FluidUI surface's owner (the run's user) shares it with users and
  // groups of their tenant, each a `participant` (sees and acts) or a
  // `viewer` (sees only). Sharing is off unless the operator turns on
  // `workspace.surface.sharing.enabled` (else a 403 `sharing_off`). Every
  // refusal of who may answers as an unknown id: a 404.

  /** A surface's member entries: to its owner, or a tenant operator of its
   *  tenant. Mirrors `GET /v1/workspaces/exposure-members/{id}`. */
  async exposureMembers(id: string, opts?: { signal?: AbortSignal }): Promise<ExposureMembers> {
    return jsonFetch<ExposureMembers>(
      this.ctx,
      `/v1/workspaces/exposure-members/${encodeURIComponent(id)}`,
      opts,
    );
  }

  /** Add entries to a surface (`mode: "add"`, the default) or replace them
   *  all (`"replace"`): its owner alone, with the `runs:create` scope. Each
   *  entry is answered `added` or `refused` with why (`member_not_found` for
   *  an unknown user or group, or another tenant's; `acl_denied`); a refused
   *  one leaves the others kept. A surface with feeds is refused 409
   *  `feeds_shared` unless `withFeeds` and the operator's
   *  `sharing.allow_with_feeds`; past `max_members`, 409 `member_limit`.
   *  Mirrors `PUT /v1/workspaces/exposure-members/{id}`. */
  async setExposureMembers(
    id: string,
    members: ExposureMemberInput[],
    opts?: { mode?: "add" | "replace"; withFeeds?: boolean; signal?: AbortSignal },
  ): Promise<ExposureMembersSet> {
    const body: Record<string, unknown> = { members };
    if (opts?.mode) body.mode = opts.mode;
    if (opts?.withFeeds) body.with_feeds = true;
    return putJSON<ExposureMembersSet>(
      this.ctx,
      `/v1/workspaces/exposure-members/${encodeURIComponent(id)}`,
      body,
      signalOpts(opts),
    );
  }

  /** Remove entries from a surface, or every entry with `"all"`: its owner
   *  or a tenant operator, with the `runs:create` scope. A member's page
   *  stops within the member stream's recheck. Mirrors
   *  `DELETE /v1/workspaces/exposure-members/{id}`. To leave a surface
   *  shared with you, use {@link leaveExposure}. */
  async removeExposureMembers(
    id: string,
    members: ExposureMemberKey[] | "all",
    opts?: { signal?: AbortSignal },
  ): Promise<ExposureMembersRemoved> {
    if (Array.isArray(members) && members.length === 0) {
      throw new TypeError('removeExposureMembers: name the entries to remove, or pass "all"');
    }
    return deleteJSON<ExposureMembersRemoved>(
      this.ctx,
      `/v1/workspaces/exposure-members/${encodeURIComponent(id)}`,
      { signal: opts?.signal, body: members === "all" ? { all: true } : { members } },
    );
  }

  /** Leave a surface shared with you: your own direct entry goes (an entry
   *  through a group stays the group's). Mirrors
   *  `DELETE /v1/workspaces/exposure-members/{id}` with an empty body. */
  async leaveExposure(id: string, opts?: { signal?: AbortSignal }): Promise<ExposureLeft> {
    return deleteJSON<ExposureLeft>(
      this.ctx,
      `/v1/workspaces/exposure-members/${encodeURIComponent(id)}`,
      opts,
    );
  }

  /** Close a page for good, live or parked (reason `closed`): its owner, or
   *  a tenant operator of its tenant. Mirrors
   *  `DELETE /v1/workspaces/exposures/{id}`. */
  async closeExposure(id: string, opts?: { signal?: AbortSignal }): Promise<ExposureClosed> {
    return deleteJSON<ExposureClosed>(
      this.ctx,
      `/v1/workspaces/exposures/${encodeURIComponent(id)}`,
      opts,
    );
  }

  /** Change a persistent surface without a run (RFC IH §6.13.7), its owner
   *  alone: `{on_event: "queue" | "start"}`, or `{persist: false}` to take
   *  persistence back (a parked surface then closes). A page that is not
   *  persistent is a 409 `not_persistent`. Mirrors
   *  `PATCH /v1/workspaces/exposures/{id}`. */
  async updateExposurePersist(
    id: string,
    update: ExposurePersistUpdate,
    opts?: { signal?: AbortSignal },
  ): Promise<ExposurePersistResult> {
    return patchJSON<ExposurePersistResult>(
      this.ctx,
      `/v1/workspaces/exposures/${encodeURIComponent(id)}`,
      update,
      opts,
    );
  }

  /** Lease a page for `ttlS` seconds, 1 to the operator's
   *  `workspace.expose.max_lease_s` (default 28800). While the lease is live
   *  the page does not close idle, and the parked interactive run that owns
   *  it does not end. The lease is the latest end any client asked for, so
   *  two clients need no coordination; renew before it ends. A `ttlS` out of
   *  range raises a 400 naming the bound; leases turned off (`max_lease_s:
   *  0`) raise a 403 `leases_off`. Mirrors
   *  `POST /v1/workspaces/exposure-leases/{id}`. */
  async leaseExposure(
    id: string,
    ttlS: number,
    opts?: { signal?: AbortSignal },
  ): Promise<ExposureLease> {
    return postJSON<ExposureLease>(
      this.ctx,
      `/v1/workspaces/exposure-leases/${encodeURIComponent(id)}`,
      { ttl_s: ttlS },
      opts,
    );
  }

  /** End a page's lease, for every client at once. The page then closes at
   *  its next idle deadline. Mirrors
   *  `DELETE /v1/workspaces/exposure-leases/{id}` (204). */
  async releaseExposureLease(id: string, opts?: { signal?: AbortSignal }): Promise<void> {
    return deleteRequest(
      this.ctx,
      `/v1/workspaces/exposure-leases/${encodeURIComponent(id)}`,
      opts,
    );
  }

  /** Mint a frame path for a page: set an `<iframe>`'s `src` to the server's
   *  base URL + `frame_path` and the page loads with no header. Its
   *  capability is valid for ten minutes on its own, then only while a lease
   *  on the page is live ({@link leaseExposure}), never past mint +
   *  `max_lease_s`; after that the frame answers 401 and a new one must be
   *  minted. Needs `LOOMCYCLE_SECRET_KEY` on the server, else a 503
   *  `frame_unavailable`. Mirrors `POST /v1/workspaces/exposure-frames/{id}`. */
  async exposureFrame(id: string, opts?: { signal?: AbortSignal }): Promise<ExposureFrame> {
    return postJSON<ExposureFrame>(
      this.ctx,
      `/v1/workspaces/exposure-frames/${encodeURIComponent(id)}`,
      undefined,
      opts,
    );
  }
}

/** The file name of an RFC 8187 `filename*=UTF-8''…` Content-Disposition, or
 *  a plain quoted `filename="…"`; undefined when there is neither. */
/** recordingName names an upload that came without a file name, by its type,
 *  so the runtime's type guess from the extension agrees with the bytes. */
function recordingName(type: string): string {
  const base = type.split(";")[0]!.trim().toLowerCase();
  const ext: Record<string, string> = {
    "audio/wav": ".wav", "audio/x-wav": ".wav", "audio/wave": ".wav",
    "audio/webm": ".webm", "video/webm": ".webm",
    "audio/mp4": ".m4a", "audio/x-m4a": ".m4a", "video/mp4": ".mp4",
    "audio/mpeg": ".mp3", "audio/ogg": ".ogg", "audio/flac": ".flac",
  };
  return "recording" + (ext[base] ?? "");
}

function dispositionFilename(header: string | null): string | undefined {
  if (!header) return undefined;
  const star = /filename\*=UTF-8''([^;]+)/i.exec(header);
  if (star) {
    try {
      return decodeURIComponent(star[1]!.trim());
    } catch {
      return undefined;
    }
  }
  const plain = /filename="([^"]*)"/i.exec(header);
  return plain ? plain[1] : undefined;
}

/** Lightweight SSE parser tailored to the run-state stream. Each
 *  frame's event name distinguishes the two kinds; data is JSON.
 *  Comment lines (": keepalive") are ignored. */
async function* parseRunStateSSE(
  reader: ReadableStreamDefaultReader<Uint8Array>,
): AsyncIterable<RunStateStreamItem | WalkStreamItem> {
  const decoder = new TextDecoder("utf-8");
  let buf = "";
  let event = "";
  let data = "";

  while (true) {
    const { value, done } = await reader.read();
    if (done) break;
    buf += decoder.decode(value, { stream: true });

    let idx;
    while ((idx = buf.indexOf("\n")) !== -1) {
      const line = buf.slice(0, idx).replace(/\r$/, "");
      buf = buf.slice(idx + 1);

      if (line === "") {
        if (event && data) {
          try {
            const parsed = JSON.parse(data) as unknown;
            if (event === "stream_open") {
              yield {
                kind: "open",
                payload: parsed as RunStateStreamItem extends { kind: "open" }
                  ? RunStateStreamItem["payload"]
                  : never,
              } as RunStateStreamItem;
            } else if (event === "run_state") {
              yield {
                kind: "event",
                payload: parsed as RunStateStreamItem extends { kind: "event" }
                  ? RunStateStreamItem["payload"]
                  : never,
              } as RunStateStreamItem;
            } else if (event === "stream_gap") {
              yield { kind: "gap", payload: parsed as { lost: number } };
            }
          } catch {
            // Drop malformed frame silently — same posture as parseSSE.
          }
        }
        event = "";
        data = "";
        continue;
      }
      if (line.startsWith("event:")) event = line.slice("event:".length).trim();
      else if (line.startsWith("data:")) data = line.slice("data:".length).trim();
    }
  }
}

/** The wire input of a typed create / fork. `promote` goes out only when the
 *  caller set it — false included — so the server's per-def default applies
 *  otherwise. */
function defWriteInput(
  op: "create" | "fork",
  name: string,
  overlay: Record<string, unknown>,
  opts?: ForkDefOptions,
): SubstrateToolInput {
  const input: SubstrateToolInput = { op, name, overlay };
  if (opts?.parentDefId) input.parent_def_id = opts.parentDefId;
  if (opts?.description) input.description = opts.description;
  if (opts?.promote !== undefined) input.promote = opts.promote;
  return input;
}

/** The body of an OutboundWebhookDef create or fork. Unlike defWriteInput's
 *  `overlay`, the tool takes the whole definition as `definition`, and a
 *  name-keyed write carries the level it is owned at. */
function outboundWebhookWriteInput(
  op: "create" | "fork",
  name: string,
  definition: OutboundWebhookDefinition | undefined,
  opts?: OutboundWebhookDefWriteOptions,
): SubstrateToolInput {
  const input: SubstrateToolInput = { op, name };
  if (definition !== undefined) input.definition = definition;
  if (opts?.level) input.level = opts.level;
  if (opts?.userId) input.user_id = opts.userId;
  if (opts?.parentDefId) input.parent_def_id = opts.parentDefId;
  if (opts?.description) input.description = opts.description;
  if (opts?.promote !== undefined) input.promote = opts.promote;
  return input;
}

/** A password-gate management body with the tenant the caller named. The
 *  POST/PATCH routes read the tenant from the body where the others read
 *  ?tenant=; like aclPath, an empty tenant is left out. */
function withTenant<T extends object>(body: T, tenant?: string): T & { tenant?: string } {
  return tenant ? { ...body, tenant } : body;
}

/** modelConfigQuery names the layer a model-configuration call is about, and
 *  what else its query carries. */
function modelConfigQuery(target?: { scope?: string; tenant?: string }, more?: Record<string, string | undefined>): string {
  const q = new URLSearchParams();
  if (target?.scope) q.set("scope", target.scope);
  if (target?.tenant) q.set("tenant", target.tenant);
  for (const [k, v] of Object.entries(more ?? {})) if (v !== undefined) q.set(k, v);
  const s = q.toString();
  return s ? `?${s}` : "";
}

function signalOpts(opts?: { signal?: AbortSignal }): { signal?: AbortSignal } | undefined {
  return opts?.signal ? { signal: opts.signal } : undefined;
}

/** The form a HookDef definition is stored in: hooks.Def.Normalize followed
 *  by Go's omitempty encoding. Applied to both sides of ensureHookDef's
 *  comparison; the stored side is already in this form, so what matters is
 *  that the overlay lands exactly where the server would put it. */
function normalizeHookDef(d: HookDefOverlay): Record<string, unknown> {
  const out: Record<string, unknown> = { event: d.event };
  const description = goTrimSpace(d.description ?? "");
  if (description) out.description = description;
  if (d.match?.tools && d.match.tools.length > 0) out.match = { tools: d.match.tools };
  const body: Record<string, unknown> = { kind: d.body.kind };
  if (d.body.kind === "code-js") {
    if (d.body.code) body.code = d.body.code;
  } else {
    if (d.body.url) body.url = d.body.url;
    if (d.body.headers && Object.keys(d.body.headers).length > 0) body.headers = d.body.headers;
    if (d.body.signing_secret) body.signing_secret = d.body.signing_secret;
  }
  out.body = body;
  out.fail_mode = d.fail_mode || "open";
  if (d.timeout_ms) out.timeout_ms = d.timeout_ms;
  return out;
}

/** strings.TrimSpace: Go's Unicode White_Space set, which is not
 *  String.prototype.trim's (Go trims U+0085 and keeps U+FEFF; JavaScript does
 *  the reverse). Trimming differently could make two descriptions the server
 *  stores differently compare equal, and skip a real change. Scanned from
 *  both ends rather than matched with /[\u2026]+$/, which backtracks
 *  quadratically on a long whitespace run that is not at the end. */
const goSpaceRe = /^[\t\n\v\f\r \u0085\u00A0\u1680\u2000-\u200A\u2028\u2029\u202F\u205F\u3000]$/;
function goTrimSpace(s: string): string {
  let start = 0;
  let end = s.length;
  while (start < end && goSpaceRe.test(s[start]!)) start++;
  while (end > start && goSpaceRe.test(s[end - 1]!)) end--;
  return s.slice(start, end);
}

/** Structural JSON equality, ignoring object key order (the server's
 *  encoding orders keys by struct field, a caller's literal by whatever it
 *  wrote). Arrays compare in order. */
function sameJSON(a: unknown, b: unknown): boolean {
  if (a === b) return true;
  if (typeof a !== "object" || typeof b !== "object" || a === null || b === null) return false;
  if (Array.isArray(a) !== Array.isArray(b)) return false;
  if (Array.isArray(a) && Array.isArray(b)) {
    return a.length === b.length && a.every((v, i) => sameJSON(v, b[i]));
  }
  const ao = a as Record<string, unknown>;
  const bo = b as Record<string, unknown>;
  const keys = Object.keys(ao);
  if (keys.length !== Object.keys(bo).length) return false;
  return keys.every((k) => Object.prototype.hasOwnProperty.call(bo, k) && sameJSON(ao[k], bo[k]));
}

/** toChangeFeedFrame types one frame of a change feed, or returns null for a
 *  frame it does not recognise.
 *
 *  The frames arrive through parseSSE, which backfills `type` from the SSE
 *  event name ONLY when the payload has none. The `feed` and `error` frames
 *  deliberately carry no `type`, so they surface as `type: "feed"` /
 *  `type: "error"`; a `change` frame
 *  carries its own change type (`memory.set`, …), so it is recognised by its
 *  numeric `seq` instead. Anything else — an event name a newer server adds —
 *  is skipped, the adapter's usual ignore-what-you-don't-know posture. */
function toChangeFeedFrame(
  raw: Record<string, unknown>,
): ChangeFeedFrame | null {
  if (raw.type === "feed") {
    // An unreadable status must not default to enabled: the frame exists so a
    // disabled feed is not mistaken for a quiet one.
    if (typeof raw.enabled !== "boolean") return null;
    const { type: _type, ...status } = raw;
    return { kind: "feed", payload: status as unknown as ChangeFeedStatus };
  }
  if (raw.type === "error") {
    // Like `feed`, the error frame carries no `type` of its own, so this one
    // was backfilled from the event name. Both fields are required: a
    // half-read error is skipped rather than surfaced as a blank one.
    if (typeof raw.code !== "string" || typeof raw.error !== "string") return null;
    const { type: _type, ...failure } = raw;
    return { kind: "error", payload: failure as unknown as ChangeFeedError };
  }
  if (typeof raw.seq === "number" && typeof raw.type === "string") {
    return { kind: "change", payload: raw as unknown as MemoryChange };
  }
  return null;
}

/** toDocumentFeedFrame types one frame of the reader's document feed, or
 *  returns null for one it does not recognise. `feed` and `error` frames are
 *  read as on the operator feed; a reader `change` carries no `seq`, so it is
 *  recognised by its `document_id`. */
function toDocumentFeedFrame(
  raw: Record<string, unknown>,
): DocumentFeedFrame | null {
  const shared = toChangeFeedFrame(raw);
  if (shared?.kind === "feed") {
    const { since: _since, ...status } = shared.payload as unknown as Record<string, unknown>;
    return { kind: "feed", payload: status as unknown as DocumentFeedStatus };
  }
  if (shared?.kind === "error") return shared;
  if (
    typeof raw.document_id === "string" &&
    typeof raw.chunk_id === "string" &&
    typeof raw.type === "string" &&
    raw.type.startsWith("document.")
  ) {
    return { kind: "change", payload: raw as unknown as DocumentFeedChange };
  }
  return null;
}

// channelOpPath builds the v0.9.x Channel CRUD URL. Two families:
//   - scope === "global" → /v1/_channels/{channel}/{op}
//   - scope === "user"   → /v1/users/{userId}/channels/{channel}/{op}
// Channel name is URL-encoded so names containing slashes
// ("findings/alpha", "_system/foo") survive transport.
function channelOpPath(
  channel: string,
  scope: "global" | "user",
  userId: string | undefined,
  op: "publish" | "subscribe" | "peek" | "ack",
): string {
  const enc = encodeURIComponent(channel);
  if (scope === "user") {
    if (!userId) {
      throw new Error(
        `loomcycle: scope="user" requires opts.userId for the channel ${op} call`,
      );
    }
    return `/v1/users/${encodeURIComponent(userId)}/channels/${enc}/${op}`;
  }
  return `/v1/_channels/${enc}/${op}`;
}

// browseQuery maps the RFC AS browse-by-subject opts to the wire query-param
// names the off-run Path/Document endpoints read from the URL (scope_id /
// tenant — matching web/src/api.ts:substratePost). Only set values are
// included; postJSON drops the query entirely when the map is empty, so a
// caller passing neither builds the same URL as before RFC AS.
function browseQuery(opts?: {
  scopeId?: string;
  tenant?: string;
}): Record<string, string> {
  const q: Record<string, string> = {};
  if (opts?.scopeId) q.scope_id = opts.scopeId;
  if (opts?.tenant) q.tenant = opts.tenant;
  return q;
}


// ---- v0.11.0 LLM Gateway helpers ----

/** serializeLLMOptions strips the AbortSignal (transport concern) and
 *  forces the stream flag to match the call mode. */
function serializeLLMOptions(opts: LLMChatOptions, stream: boolean): Record<string, unknown> {
  const { signal: _signal, ...rest } = opts;
  return { ...rest, stream };
}

/** parseLLMStreamFrames drains an SSE stream from /v1/_llm/chat and
 *  yields one LLMChatStreamItem per frame. Unlike parseSSE in
 *  stream.ts, the gateway's frames discriminate purely by the SSE
 *  event name — there's no `type` field on the data payload. */
async function* parseLLMStreamFrames(
  reader: ReadableStreamDefaultReader<Uint8Array>,
): AsyncIterable<LLMChatStreamItem> {
  const decoder = new TextDecoder("utf-8");
  let buf = "";
  let event = "";
  let data = "";

  const flush = (): LLMChatStreamItem | null => {
    if (!event || !data) {
      event = "";
      data = "";
      return null;
    }
    try {
      const payload = JSON.parse(data);
      const item = { kind: event, payload } as LLMChatStreamItem;
      event = "";
      data = "";
      return item;
    } catch {
      event = "";
      data = "";
      return null;
    }
  };

  while (true) {
    const { value, done } = await reader.read();
    if (done) break;
    buf += decoder.decode(value, { stream: true });

    let idx;
    while ((idx = buf.indexOf("\n")) !== -1) {
      const line = buf.slice(0, idx).replace(/\r$/, "");
      buf = buf.slice(idx + 1);

      if (line === "") {
        const item = flush();
        if (item) yield item;
        continue;
      }
      if (line.startsWith("event:")) event = line.slice("event:".length).trim();
      else if (line.startsWith("data:")) data = line.slice("data:".length).trim();
      // Keepalive comment lines (`:keepalive`) are silently dropped.
    }
  }
  // Drain a final un-newlined frame on connection close.
  if (buf.length > 0) {
    const line = buf.replace(/\r$/, "");
    if (line.startsWith("event:")) event = line.slice("event:".length).trim();
    else if (line.startsWith("data:")) data = line.slice("data:".length).trim();
  }
  const item = flush();
  if (item) yield item;
}
