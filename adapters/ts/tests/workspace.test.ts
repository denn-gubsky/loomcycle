/**
 * The workspace client (RFC IO §8, Amendment 1 §12 item 10): a program in a
 * workspace calls loomcycle through its app address. Each typed method must
 * become the right `{tool, input}` on POST <address>/v1/call with no bearer;
 * a method with no app mapping must be refused by name without a request;
 * the address's answers must surface as typed errors.
 */

import { describe, it, expect, vi, type Mock } from "vitest";
import { LoomcycleClient } from "../src/client.js";
import { WorkspaceAppError, WorkspaceModeError, WorkspaceToolError, type WorkspaceSelf } from "../src/workspace.js";

const SECRET = "c0ffee".repeat(10);
const ADDRESS = `http://127.0.0.1:41234/${SECRET}/`;
const BASE = ADDRESS.slice(0, -1);

type Answer = { status?: number; body?: string; headers?: Record<string, string> };

/** A workspace client over a fetch mock answering from a queue (200 with
 *  `{}` once the queue is empty). */
function workspaceClient(answers: Answer[] = []): { client: LoomcycleClient; fetchMock: Mock } {
  const queue = [...answers];
  const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => {
    const a = queue.shift() ?? {};
    return new Response(a.body ?? "{}", { status: a.status ?? 200, headers: a.headers });
  });
  const client = LoomcycleClient.fromWorkspace({
    env: { LOOMCYCLE_API_URL: ADDRESS },
    fetch: fetchMock as unknown as typeof fetch,
  });
  return { client, fetchMock };
}

/** The one call the mock saw: its URL, method, headers and `{tool, input}`. */
function sentCall(fetchMock: Mock, i = 0) {
  const [url, init] = fetchMock.mock.calls[i] as [string, RequestInit];
  return {
    url,
    method: init.method,
    headers: new Headers(init.headers),
    body: init.body === undefined ? undefined : (JSON.parse(init.body as string) as { tool: string; input: unknown }),
  };
}

describe("fromWorkspace: typed methods become {tool, input} on /v1/call", () => {
  const cases: Array<{
    name: string;
    run: (c: LoomcycleClient) => Promise<unknown>;
    tool: string;
    input: unknown;
  }> = [
    {
      name: "path()",
      run: (c) => c.path({ op: "ls", scope: "user", path: "/docs" }),
      tool: "Path",
      input: { op: "ls", scope: "user", path: "/docs" },
    },
    {
      name: "document()",
      run: (c) => c.document({ op: "get_document", scope: "user", id: "d1" }),
      tool: "Document",
      input: { op: "get_document", scope: "user", id: "d1" },
    },
    {
      name: "copyDocuments() (built on document())",
      run: (c) => c.copyDocuments({ scope: "user", to_scope: "tenant", document_ids: ["d1"] }),
      tool: "Document",
      input: { op: "copy_documents", scope: "user", to_scope: "tenant", document_ids: ["d1"] },
    },
    {
      name: "calc()",
      run: (c) => c.calc({ expr: "0.1 + 0.2" }),
      tool: "Calc",
      input: { expr: "0.1 + 0.2" },
    },
    {
      name: "decide()",
      run: (c) => c.decide({ state: { text: "hi" }, questions: { q: { type: "noul" } } as never, model: "m" }),
      tool: "Decision",
      input: { state: { text: "hi" }, questions: { q: { type: "noul" } }, model: "m" },
    },
    {
      name: "memory()",
      run: (c) => c.memory({ op: "get", scope: "user", key: "k" }),
      tool: "Memory",
      input: { op: "get", scope: "user", key: "k" },
    },
    {
      name: "file()",
      run: (c) => c.file({ op: "ls", where: "inbox" }),
      tool: "File",
      input: { op: "ls", where: "inbox" },
    },
    {
      name: "callTool()",
      run: (c) => c.callTool("Recall", { query: "x" }),
      tool: "Recall",
      input: { query: "x" },
    },
  ];

  for (const tc of cases) {
    it(`${tc.name} posts ${tc.tool} with the tool's input and no bearer`, async () => {
      const { client, fetchMock } = workspaceClient([{ body: '{"ok":true}' }]);
      const res = await tc.run(client);
      expect(res).toEqual({ ok: true });
      expect(fetchMock).toHaveBeenCalledTimes(1);
      const call = sentCall(fetchMock);
      expect(call.url).toBe(`${BASE}/v1/call`);
      expect(call.method).toBe("POST");
      expect(call.headers.get("Authorization")).toBeNull();
      expect(call.body).toEqual({ tool: tc.tool, input: tc.input });
    });
  }

  it("sql.query is Memory sql_query and its rows come back keyed by column", async () => {
    const { client, fetchMock } = workspaceClient([
      { body: JSON.stringify({ columns: ["id", "name"], rows: [[1, "a"]], truncated: false }) },
    ]);
    const res = await client.sql.query({ scope: "user", statement: "SELECT id, name FROM t WHERE id = ?", args: [1] });
    expect(res).toEqual({ columns: ["id", "name"], rows: [{ id: 1, name: "a" }], truncated: false });
    expect(sentCall(fetchMock).body).toEqual({
      tool: "Memory",
      input: { op: "sql_query", scope: "user", statement: "SELECT id, name FROM t WHERE id = ?", args: [1] },
    });
  });

  it("sql.query reads the tool's null columns as none", async () => {
    const { client } = workspaceClient([{ body: JSON.stringify({ columns: null, rows: null, truncated: false }) }]);
    const res = await client.sql.query({ scope: "tenant", statement: "SELECT 1 WHERE 0" });
    expect(res).toEqual({ columns: [], rows: [], truncated: false });
  });

  it("sql.exec is Memory sql_exec and answers rowsAffected", async () => {
    const { client, fetchMock } = workspaceClient([{ body: JSON.stringify({ rows_affected: 3, last_insert_id: 0 }) }]);
    const res = await client.sql.exec({ scope: "user", statement: "DELETE FROM t" });
    expect(res).toEqual({ rowsAffected: 3 });
    expect(sentCall(fetchMock).body).toEqual({
      tool: "Memory",
      input: { op: "sql_exec", scope: "user", statement: "DELETE FROM t" },
    });
  });

  it("callTool() returns a tool's plain-text result as text", async () => {
    const { client } = workspaceClient([{ body: "a.txt:1:hello" }]);
    expect(await client.callTool("Grep", { pattern: "hello" })).toBe("a.txt:1:hello");
  });

  it("workspaceSelf() GETs /v1/self and reads the shared flag", async () => {
    const self = {
      run_id: "r1",
      agent: "builder",
      workspace_id: "w1",
      workspace: "ws",
      tools: { Path: ["ls"] },
      tool_names: ["Path"],
      scopes: ["user"],
      rate_per_s: 20,
      shared: true,
      protocol: 1,
    };
    const { client, fetchMock } = workspaceClient([{ body: JSON.stringify(self) }]);
    expect(await client.workspaceSelf()).toEqual(self);
    const call = sentCall(fetchMock);
    expect(call.url).toBe(`${BASE}/v1/self`);
    expect(call.method).toBe("GET");
    expect(call.body).toBeUndefined();
  });

  it("workspaceSelf() reads the binding's model budget when the grant has one", async () => {
    // Typed, so tsconfig.test.json fails if WorkspaceSelf loses the field.
    const self: WorkspaceSelf = {
      run_id: "r1",
      agent: "builder",
      workspace_id: "w1",
      workspace: "ws",
      tools: { Llm: ["chat"] },
      tool_names: ["Llm"],
      scopes: [],
      rate_per_s: 20,
      shared: false,
      protocol: 1,
      model_budget: { tokens: 2_000_000, tokens_used: 1_500_000, tokens_left: 500_000, usd: 2, usd_used: 1.25 },
    };
    const { client } = workspaceClient([{ body: JSON.stringify(self) }]);
    const got = await client.workspaceSelf();
    expect(got.model_budget?.tokens_left).toBe(500_000);
    expect(got.model_budget?.usd_used).toBe(1.25);
    expect(got).toEqual(self);
  });
});

describe("fromWorkspace: a method with no app mapping is refused by name, unsent", () => {
  const refused: Array<{ name: string; run: (c: LoomcycleClient) => unknown }> = [
    { name: "sql.batch", run: (c) => c.sql.batch({ scope: "user", statements: [{ statement: "SELECT 1" }] }) },
    { name: "sql.schema", run: (c) => c.sql.schema({ scope: "user" }) },
    { name: "whoami", run: (c) => c.whoami() },
    {
      name: "runStreaming",
      run: async (c) => {
        for await (const _ of c.runStreaming({ agent: "a", segments: [] } as never)) void _;
      },
    },
    { name: "path() with a browse override", run: (c) => c.path({ op: "ls", path: "/" }, { scopeId: "someone" }) },
    { name: "connectClientTools", run: (c) => c.connectClientTools({ tools: [], onInvoke: async () => "" } as never) },
    // Each would hand back a URL holding the address (a capability).
    { name: "exportSnapshotURL", run: (c) => c.exportSnapshotURL("s1") },
    { name: "documentAssetUrl", run: (c) => c.documentAssetUrl("c1") },
    { name: "oauth", run: (c) => c.oauth },
  ];

  for (const tc of refused) {
    it(`${tc.name} throws workspace_unsupported`, async () => {
      const { client, fetchMock } = workspaceClient();
      const err = await Promise.resolve()
        .then(() => tc.run(client))
        .then(
          () => undefined,
          (e: unknown) => e,
        );
      expect(err).toBeInstanceOf(WorkspaceModeError);
      expect((err as WorkspaceModeError).code).toBe("workspace_unsupported");
      expect((err as Error).message).not.toContain(SECRET);
      expect(fetchMock).not.toHaveBeenCalled();
    });
  }

  it("memory() on a client not made by fromWorkspace throws workspace_only", async () => {
    const fetchMock = vi.fn();
    const client = new LoomcycleClient({ baseUrl: "http://x", fetch: fetchMock as unknown as typeof fetch });
    await expect(client.memory({ op: "get" })).rejects.toMatchObject({ code: "workspace_only" });
    await expect(client.file({ op: "ls" })).rejects.toBeInstanceOf(WorkspaceModeError);
    await expect(client.workspaceSelf()).rejects.toBeInstanceOf(WorkspaceModeError);
    expect(fetchMock).not.toHaveBeenCalled();
  });
});

describe("fromWorkspace: the address's answers are typed errors", () => {
  const refusals: Array<{ status: number; code: string; retryable: boolean; retryAfter?: string }> = [
    { status: 403, code: "app_op_not_granted", retryable: false },
    { status: 403, code: "app_tool_unsupported", retryable: false },
    { status: 403, code: "app_surface_shared", retryable: false },
    { status: 410, code: "binding_ended", retryable: false },
    { status: 503, code: "run_not_live", retryable: true },
    { status: 429, code: "rate_limited", retryable: true, retryAfter: "1" },
    { status: 413, code: "too_large", retryable: false },
    { status: 502, code: "unavailable", retryable: true },
  ];

  for (const r of refusals) {
    it(`${r.status} ${r.code} is a WorkspaceAppError with that code`, async () => {
      const { client } = workspaceClient([
        {
          status: r.status,
          body: JSON.stringify({ error: r.code, detail: "because" }),
          headers: r.retryAfter ? { "Retry-After": r.retryAfter } : undefined,
        },
      ]);
      const err = await client.document({ op: "get_document", id: "d1" }).catch((e: unknown) => e);
      expect(err).toBeInstanceOf(WorkspaceAppError);
      const e = err as WorkspaceAppError;
      expect(e.code).toBe(r.code);
      expect(e.status).toBe(r.status);
      expect(e.detail).toBe("because");
      expect(e.retryable).toBe(r.retryable);
      expect(e.retryAfterS).toBe(r.retryAfter ? Number(r.retryAfter) : undefined);
    });
  }

  // The relay answers a wrong secret or Host with a bare 404, a cut body
  // with a bare 400, and a wrong method with a bare 405: none clears by
  // waiting, so none may read as a retryable unavailable.
  const unnamed: Array<{ status: number; code: string }> = [
    { status: 404, code: "address_refused" },
    { status: 400, code: "invalid" },
    { status: 405, code: "method_not_allowed" },
  ];
  for (const u of unnamed) {
    it(`a bare ${u.status} is ${u.code} and not retryable`, async () => {
      const { client } = workspaceClient([{ status: u.status, body: "" }]);
      const err = (await client.memory({ op: "get" }).catch((e: unknown) => e)) as WorkspaceAppError;
      expect(err).toBeInstanceOf(WorkspaceAppError);
      expect(err.code).toBe(u.code);
      expect(err.status).toBe(u.status);
      expect(err.retryable).toBe(false);
      expect(err.message).not.toContain(SECRET);
    });
  }

  it("a 422 longer than 1 KiB is cut in the message and kept whole in .text", async () => {
    const long = "x".repeat(5000);
    const { client } = workspaceClient([{ status: 422, body: long }]);
    const err = (await client.memory({ op: "get" }).catch((e: unknown) => e)) as WorkspaceToolError;
    expect(err).toBeInstanceOf(WorkspaceToolError);
    expect(err.text).toBe(long);
    expect(err.message.length).toBeLessThan(1100);
    expect(err.message).toContain("3976 more characters in .text");
  });

  it("a 422 is the tool's own error, with Calc's code", async () => {
    const { client } = workspaceClient([
      { status: 422, body: JSON.stringify({ error: "division_by_zero", detail: "1/0" }) },
    ]);
    const err = (await client.calc({ expr: "1/0" }).catch((e: unknown) => e)) as WorkspaceToolError;
    expect(err).toBeInstanceOf(WorkspaceToolError);
    expect(err.tool).toBe("Calc");
    expect(err.status).toBe(422);
    expect(err.code).toBe("division_by_zero");
  });

  it("a 422 with plain text keeps the tool's text as the message", async () => {
    const { client } = workspaceClient([{ status: 422, body: "no such key" }]);
    const err = (await client.memory({ op: "get", key: "k" }).catch((e: unknown) => e)) as WorkspaceToolError;
    expect(err).toBeInstanceOf(WorkspaceToolError);
    expect(err.tool).toBe("Memory");
    expect(err.message).toBe("no such key");
    expect(err.code).toBeUndefined();
  });
});

describe("fromWorkspace: the shim's own inputs", () => {
  it("takes a Request object and sends its body as the tool's input", async () => {
    const { fetchMock } = workspaceClient([{ body: '{"ok":true}' }]);
    const shim = (LoomcycleClient.fromWorkspace({
      env: { LOOMCYCLE_API_URL: ADDRESS },
      fetch: fetchMock as unknown as typeof fetch,
    }) as unknown as { app: { fetchShim: typeof fetch } }).app.fetchShim;
    const resp = await shim(
      new Request(`${BASE}/v1/_path`, { method: "POST", body: JSON.stringify({ op: "ls", path: "/" }) }),
    );
    expect(resp.status).toBe(200);
    expect(await resp.json()).toEqual({ ok: true });
    expect(sentCall(fetchMock).body).toEqual({ tool: "Path", input: { op: "ls", path: "/" } });
  });

  it("refuses a request outside the app address without sending it", async () => {
    const { fetchMock } = workspaceClient();
    const shim = (LoomcycleClient.fromWorkspace({
      env: { LOOMCYCLE_API_URL: ADDRESS },
      fetch: fetchMock as unknown as typeof fetch,
    }) as unknown as { app: { fetchShim: typeof fetch } }).app.fetchShim;
    for (const url of ["http://127.0.0.1:41234/other/v1/_path", `${BASE}x/v1/_path`, "http://evil.example/v1/_path"]) {
      const err = await shim(url, { method: "POST", body: "{}" }).catch((e: unknown) => e);
      expect(err).toBeInstanceOf(WorkspaceModeError);
      expect((err as WorkspaceModeError).code).toBe("workspace_unsupported");
    }
    expect(fetchMock).not.toHaveBeenCalled();
  });
});

describe("fromWorkspace: the address", () => {
  it("is refused as missing when LOOMCYCLE_API_URL is unset or empty", () => {
    for (const env of [{}, { LOOMCYCLE_API_URL: "  " }]) {
      expect(() => LoomcycleClient.fromWorkspace({ env })).toThrow(
        expect.objectContaining({ code: "workspace_address_missing" }),
      );
    }
  });

  it("is refused as invalid when it is not an http(s) URL, without echoing it", () => {
    for (const bad of ["not a url", `file:///${SECRET}`]) {
      let err: unknown;
      try {
        LoomcycleClient.fromWorkspace({ env: { LOOMCYCLE_API_URL: bad } });
      } catch (e) {
        err = e;
      }
      expect(err).toBeInstanceOf(WorkspaceModeError);
      expect((err as WorkspaceModeError).code).toBe("workspace_address_invalid");
      expect((err as Error).message).not.toContain(SECRET);
    }
  });

  it("drops every trailing slash of the address", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => new Response("{}", { status: 200 }));
    const client = LoomcycleClient.fromWorkspace({
      env: { LOOMCYCLE_API_URL: BASE + "/".repeat(10000) },
      fetch: fetchMock as unknown as typeof fetch,
    });
    await client.path({ op: "ls", path: "/" });
    expect(fetchMock.mock.calls[0]![0]).toBe(`${BASE}/v1/call`);
  });

  it("is read from process.env by default", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => new Response("{}", { status: 200 }));
    vi.stubEnv("LOOMCYCLE_API_URL", ADDRESS);
    vi.stubGlobal("fetch", fetchMock);
    try {
      const client = LoomcycleClient.fromWorkspace();
      await client.path({ op: "ls", path: "/" });
      expect(fetchMock.mock.calls[0]![0]).toBe(`${BASE}/v1/call`);
    } finally {
      vi.unstubAllEnvs();
      vi.unstubAllGlobals();
    }
  });
});
