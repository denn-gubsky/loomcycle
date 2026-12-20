/**
 * The client's workspace mode (RFC IO §8, Amendment 1 §12 item 10): a
 * program running inside a loomcycle workspace calls loomcycle as the run
 * that owns the workspace, through the app address the worker gives it in
 * `LOOMCYCLE_API_URL`.
 *
 * The address takes two calls: `POST <address>/v1/call` with
 * `{"tool", "input"}` (the input a model's call of that tool takes) and
 * `GET <address>/v1/self`. It is a capability: whoever holds it acts as the
 * run, so no bearer is sent and the address never appears in an error
 * message this module makes.
 *
 * {@link WorkspaceAppTransport.fetchShim} is the fetch a workspace client is
 * built with. It rewrites the client's tool-shaped routes onto `/v1/call`
 * and refuses every other request with {@link WorkspaceModeError}, so a
 * method with no app mapping fails by name instead of reaching a route the
 * address does not serve.
 *
 * Dependency-free: Node 18+ globals (fetch, Response, URL) only.
 */

import { LoomcycleError } from "./errors.js";

/** The variable a workspace process finds its app address in. */
export const WORKSPACE_API_URL_ENV = "LOOMCYCLE_API_URL";

/** The refusals the app address names in `{"error", "detail"}`: the core's
 *  (the binding, the grant, the run) and the relay's and worker's (the
 *  address's own bounds). Open-ended: a newer server may name others. */
export type AppRefusalCode =
  | "run_not_live"
  | "binding_ended"
  | "rate_limited"
  | "too_large"
  | "too_many_bindings"
  | "app_surface_shared"
  | "app_model_unavailable"
  | "app_call_failed"
  | "app_tool_not_granted"
  | "app_tool_unsupported"
  | "app_op_forbidden"
  | "app_op_unknown"
  | "app_op_wildcard"
  | "app_op_not_granted"
  | "app_scope_not_granted"
  | "app_budget_required"
  | "app_budget_above_ceiling"
  | "app_sql_unclassifiable"
  | "app_workspace_not_bound"
  | "app_input_invalid"
  | "unavailable"
  | "unknown_call"
  | "method_not_allowed"
  | "invalid"
  // The client's name for an answer with no named refusal, by its status
  // (a 404: the address is wrong, or no longer served). Never retryable.
  | "address_refused"
  | (string & {});

/** Refusals that can clear on their own: the run is between replicas or
 *  paused, the binding's rate or the address's calls in flight are spent,
 *  the run holds too many bindings for now, or the worker could not reach
 *  the runtime. */
const RETRYABLE_APP_CODES: ReadonlySet<string> = new Set([
  "run_not_live",
  "rate_limited",
  "too_many_bindings",
  "unavailable",
]);

/** A call the app address refused by name. `code` is the refusal's name
 *  ({@link AppRefusalCode}), `detail` its sentence, `status` the HTTP status
 *  it came with. `binding_ended` is final for this address: the run ended,
 *  the workspace was released or parked, or the grant changed.
 *
 *  `retryable` says the refusal can clear on its own, not that the call did
 *  nothing. An `unavailable` answer (the runtime's answer was lost or cut, or
 *  the call ran out of time and was cancelled) may come after the call
 *  already ran: a write may have been applied. Retry only a read or an
 *  idempotent write; check before repeating any other. */
export class WorkspaceAppError extends LoomcycleError {
  readonly detail: string;
  /** Seconds the address asked to wait before trying again, when it said. */
  readonly retryAfterS?: number;

  constructor(
    code: AppRefusalCode,
    detail: string,
    opts: { status: number; bodyText?: string; retryAfterS?: number },
  ) {
    super(detail ? `${code}: ${detail}` : code, { status: opts.status, bodyText: opts.bodyText, code });
    this.name = "WorkspaceAppError";
    this.detail = detail;
    this.retryAfterS = opts.retryAfterS;
  }

  override get retryable(): boolean {
    return this.code !== undefined && RETRYABLE_APP_CODES.has(this.code);
  }
}

/** The most of a tool's error text the message carries. */
const TOOL_ERROR_MESSAGE_MAX = 1024;

/** The tool ran and answered with its own error (the address's 422), as a
 *  model's call of it would get. `tool` names it; `text` is the tool's whole
 *  text, and the message its first 1 KiB (marked when cut), since a message
 *  ends up in logs. `code` is the tool's own code when its text is a JSON
 *  object with a string `error` (Calc's refusals are). */
export class WorkspaceToolError extends LoomcycleError {
  readonly tool: string;
  readonly text: string;

  constructor(tool: string, text: string, opts: { status: number; code?: string }) {
    const message =
      text.length > TOOL_ERROR_MESSAGE_MAX
        ? `${text.slice(0, TOOL_ERROR_MESSAGE_MAX)}… [${text.length - TOOL_ERROR_MESSAGE_MAX} more characters in .text]`
        : text || `${tool} failed`;
    super(message, { status: opts.status, bodyText: text.slice(0, 1024), code: opts.code });
    this.name = "WorkspaceToolError";
    this.tool = tool;
    this.text = text;
  }
}

/** Why a workspace-mode call was refused before anything was sent:
 *  - `workspace_address_missing`: `LOOMCYCLE_API_URL` is not set (the
 *    process is not in a workspace whose agent holds an app grant, or was
 *    not started by an op that gives the address).
 *  - `workspace_address_invalid`: it is set but is not an http(s) URL.
 *  - `workspace_unsupported`: the method has no app mapping (a REST-only
 *    route such as `sql.batch`, `sql.schema`, a run, a definition).
 *  - `workspace_only`: a tool-shaped method (`memory()`, `file()`,
 *    `callTool()`, `workspaceSelf()`) on a client not made by
 *    `fromWorkspace()`. */
export type WorkspaceModeErrorCode =
  | "workspace_address_missing"
  | "workspace_address_invalid"
  | "workspace_unsupported"
  | "workspace_only";

/** A refusal made in the client, before any request: see
 *  {@link WorkspaceModeErrorCode}. */
export class WorkspaceModeError extends LoomcycleError {
  constructor(code: WorkspaceModeErrorCode, message: string) {
    super(message, { code });
    this.name = "WorkspaceModeError";
  }
}

/** What `GET <address>/v1/self` answers: what the binding lets the program
 *  do now. `tools` maps each granted tool to its granted ops (an op-less
 *  tool has the single op `call`). `shared` says the program may be called
 *  while a surface on its workspace is shared with other people. `protocol`
 *  is the server's app protocol version. */
export interface WorkspaceSelf {
  run_id: string;
  agent: string;
  workspace_id: string;
  workspace: string;
  tools: Record<string, string[]>;
  tool_names: string[];
  scopes: string[];
  rate_per_s: number;
  shared: boolean;
  protocol: number;
  /** The binding's model budget and what it has spent, present only when
   *  the grant has a `model_budget`. `usd` and `usd_used` are absent when
   *  the grant sets no cost bound. */
  model_budget?: WorkspaceModelBudget;
}

/** A binding's model budget as `GET /v1/self` reports it (RFC IO §5.2). */
export interface WorkspaceModelBudget {
  tokens: number;
  tokens_used: number;
  tokens_left: number;
  usd?: number;
  usd_used?: number;
}

/** A tool's input as a model would send it: an object, usually with `op`. */
export type WorkspaceToolInput = Record<string, unknown>;

/** Options of {@link LoomcycleClient.fromWorkspace}. */
export interface FromWorkspaceOptions {
  /** Where to read `LOOMCYCLE_API_URL` from. Default: `process.env`. */
  env?: Record<string, string | undefined>;
  /** The fetch the calls go out on. Default: the global fetch. */
  fetch?: typeof fetch;
}

/** The client's tool-shaped routes and the tool each one is. The body each
 *  posts is the tool's input as it is. */
const TOOL_ROUTES: Readonly<Record<string, string>> = {
  "/v1/_path": "Path",
  "/v1/_document": "Document",
  "/v1/_calc": "Calc",
  "/v1/_decide": "Decision",
};

/** `client.sql.query` / `client.sql.exec` (`/v1/_memory/sql/{scope}/{op}`):
 *  the Memory tool's `sql_query` / `sql_exec`. `batch` and `schema` are
 *  route-only and have no tool op. */
const SQL_ROUTE = /^\/v1\/_memory\/sql\/([^/]+)\/(query|exec)$/;

/** The transport of a workspace client: the address, and the one call
 *  shape it takes. */
export class WorkspaceAppTransport {
  /** The address without its trailing slash. A capability: never logged
   *  or put in an error by this module. */
  readonly baseUrl: string;
  private readonly fetchImpl: typeof fetch;

  private constructor(baseUrl: string, fetchImpl: typeof fetch) {
    this.baseUrl = baseUrl;
    this.fetchImpl = fetchImpl;
  }

  /** The transport of the address in `LOOMCYCLE_API_URL`, or a
   *  {@link WorkspaceModeError} saying why there is none. */
  static fromEnv(opts: FromWorkspaceOptions = {}): WorkspaceAppTransport {
    const env = opts.env ?? (globalThis as { process?: { env?: Record<string, string | undefined> } }).process?.env ?? {};
    const raw = env[WORKSPACE_API_URL_ENV]?.trim();
    if (!raw) {
      throw new WorkspaceModeError(
        "workspace_address_missing",
        `${WORKSPACE_API_URL_ENV} is not set: this process has no app address (it runs outside a workspace, ` +
          "or the agent that owns the workspace holds no app grant)",
      );
    }
    let u: URL;
    try {
      u = new URL(raw);
    } catch {
      throw new WorkspaceModeError("workspace_address_invalid", `${WORKSPACE_API_URL_ENV} is not a URL`);
    }
    if (u.protocol !== "http:" && u.protocol !== "https:") {
      throw new WorkspaceModeError("workspace_address_invalid", `${WORKSPACE_API_URL_ENV} is not an http(s) URL`);
    }
    let end = raw.length;
    while (end > 0 && raw[end - 1] === "/") end--;
    return new WorkspaceAppTransport(raw.slice(0, end), opts.fetch ?? fetch);
  }

  /** POST `/v1/call` with `{tool, input}` and return the tool's result:
   *  parsed JSON, or the text as it is when it is not JSON (Read, Grep and
   *  Glob answer text). */
  async call(tool: string, input: WorkspaceToolInput, signal?: AbortSignal): Promise<unknown> {
    const text = await this.callText(tool, input, signal);
    try {
      return JSON.parse(text) as unknown;
    } catch {
      return text;
    }
  }

  /** GET `/v1/self`: what the binding allows now. */
  async self(signal?: AbortSignal): Promise<WorkspaceSelf> {
    const resp = await this.fetchImpl(`${this.baseUrl}/v1/self`, { method: "GET", signal });
    const text = await resp.text();
    if (resp.status !== 200) throw answerError("self", resp, text);
    return JSON.parse(text) as WorkspaceSelf;
  }

  /** The tool's result text, or the error its answer names. */
  private async callText(tool: string, input: WorkspaceToolInput, signal?: AbortSignal): Promise<string> {
    const resp = await this.fetchImpl(`${this.baseUrl}/v1/call`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ tool, input }),
      signal,
    });
    const text = await resp.text();
    if (resp.status !== 200) throw answerError(tool, resp, text);
    return text;
  }

  /** The fetch a workspace client's methods go out on: a tool-shaped route
   *  becomes a `/v1/call`, its 200 answered as the route answers one;
   *  anything else is refused with {@link WorkspaceModeError}. */
  readonly fetchShim: typeof fetch = async (input, init) => {
    const { url, method, body, signal } = await requestParts(input, init);
    if (!url.startsWith(this.baseUrl + "/")) {
      throw unsupported("a request outside the app address");
    }
    const target = url.slice(this.baseUrl.length);
    const [path, query] = splitQuery(target);
    if (query) {
      throw unsupported(`${path} with ?${[...new URLSearchParams(query).keys()].join("&")}: the app address takes no browse overrides`);
    }
    const tool = TOOL_ROUTES[path];
    const sql = SQL_ROUTE.exec(path);
    if (method !== "POST" || (!tool && !sql)) {
      throw unsupported(`${method} ${path}`);
    }
    const parsed = parseBody(body, path);
    if (tool) {
      return jsonOK(await this.callText(tool, parsed, signal));
    }
    const [, scope, op] = sql!;
    const toolInput: WorkspaceToolInput = { op: `sql_${op}`, scope: decodeURIComponent(scope!), statement: parsed.statement };
    if (parsed.args !== undefined) toolInput.args = parsed.args;
    const text = await this.callText("Memory", toolInput, signal);
    if (op === "query") {
      // The tool writes a query with no columns as null; the route, which
      // the client reads, as [].
      const res = JSON.parse(text) as { columns?: unknown; rows?: unknown; truncated?: unknown };
      return jsonOK(JSON.stringify({ columns: res.columns ?? [], rows: res.rows ?? [], truncated: res.truncated ?? false }));
    }
    return jsonOK(text);
  };
}

function unsupported(what: string): WorkspaceModeError {
  return new WorkspaceModeError(
    "workspace_unsupported",
    `not available to a workspace program: ${what}. A workspace client calls tools through its app address ` +
      "(path, document, calc, decide, sql.query, sql.exec, memory, file, callTool, workspaceSelf)",
  );
}

/** The error an answer other than 200 is: the tool's own error (422), else
 *  the refusal the body names, else (a body with no name: the relay's bare
 *  404 for a wrong secret or Host, its bare 400 for a cut body, a 405) the
 *  name of its status. None of those clears by waiting, so none of them is
 *  `unavailable`. */
function answerError(tool: string, resp: Response, text: string): LoomcycleError {
  const body = jsonObject(text);
  if (resp.status === 422) {
    return new WorkspaceToolError(tool, text, {
      status: resp.status,
      code: typeof body?.error === "string" ? body.error : undefined,
    });
  }
  const code = typeof body?.error === "string" && body.error ? body.error : unnamedRefusal(resp.status);
  const detail = typeof body?.detail === "string" ? body.detail : `the app address answered ${resp.status}`;
  const after = Number(resp.headers.get("Retry-After"));
  return new WorkspaceAppError(code, detail, {
    status: resp.status,
    bodyText: text.slice(0, 1024),
    retryAfterS: Number.isFinite(after) && after > 0 ? after : undefined,
  });
}

/** The code of an answer whose body names none, by its status. */
function unnamedRefusal(status: number): AppRefusalCode {
  switch (status) {
    case 404:
      return "address_refused";
    case 400:
      return "invalid";
    case 405:
      return "method_not_allowed";
    case 429:
      return "rate_limited";
    case 502:
    case 503:
    case 504:
      return "unavailable";
  }
  return "address_refused";
}

function jsonObject(text: string): Record<string, unknown> | undefined {
  try {
    const v = JSON.parse(text) as unknown;
    return v !== null && typeof v === "object" && !Array.isArray(v) ? (v as Record<string, unknown>) : undefined;
  } catch {
    return undefined;
  }
}

function parseBody(body: string | undefined, path: string): WorkspaceToolInput {
  const v = body === undefined ? undefined : jsonObject(body);
  if (v === undefined) {
    throw new WorkspaceModeError("workspace_unsupported", `${path}: a tool's input is a JSON object`);
  }
  return v;
}

function jsonOK(text: string): Response {
  return new Response(text, { status: 200, headers: { "Content-Type": "application/json" } });
}

function splitQuery(target: string): [string, string] {
  const i = target.indexOf("?");
  return i < 0 ? [target, ""] : [target.slice(0, i), target.slice(i + 1)];
}

/** The parts of a fetch call the shim reads. The client passes a URL
 *  string and a string body; a Request is read too. */
async function requestParts(
  input: Parameters<typeof fetch>[0],
  init: RequestInit | undefined,
): Promise<{ url: string; method: string; body?: string; signal?: AbortSignal }> {
  if (typeof input === "string" || input instanceof URL) {
    const b = init?.body;
    if (b !== undefined && b !== null && typeof b !== "string") {
      throw new WorkspaceModeError("workspace_unsupported", "a request body that is not JSON text");
    }
    return {
      url: String(input),
      method: (init?.method ?? "GET").toUpperCase(),
      body: b ?? undefined,
      signal: init?.signal ?? undefined,
    };
  }
  const req = new Request(input, init);
  const text = req.body ? await req.text() : undefined;
  return { url: req.url, method: req.method.toUpperCase(), body: text, signal: req.signal };
}
