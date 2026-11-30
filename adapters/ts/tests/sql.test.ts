/**
 * Tests for client.sql (RFC HN P3) → /v1/_memory/sql/{scope}/{query,exec,batch,schema}:
 * the request each method sends, the shape it hands back (rows zipped into
 * objects, camelCase), and how the route's typed refusals surface.
 */

import { describe, it, expect } from "vitest";
import { makeClient, jsonResponse } from "./helpers.js";
// Through the package index, as a consumer imports them: a name left out of
// the index fails this file's typecheck.
import {
  AclDeniedError,
  InvalidArgumentError,
  LoomcycleError,
  LoomcycleSqlError,
  SessionBusyError,
} from "../src/index.js";
import type { SqlBatchResult, SqlErrorCode, SqlQueryResult, SqlSchema, SqlScope } from "../src/index.js";

const BASE = "http://test-loomcycle:8787";

function call(fetchMock: ReturnType<typeof makeClient>["fetchMock"], i = 0) {
  const [url, init] = fetchMock.mock.calls[i]!;
  return {
    url: url as string,
    method: init!.method,
    headers: init!.headers as Record<string, string>,
    body: init!.body === undefined ? undefined : JSON.parse(init!.body as string),
  };
}

describe("client.sql.query", () => {
  it("POSTs statement and args to the scope's query route and zips rows into objects", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({ columns: ["id", "name", "n"], rows: [[1, "a", "9007199254740993"], [2, "b", null]], truncated: false }),
    ]);

    const res = await client.sql.query({ scope: "tenant", statement: "SELECT id, name, n FROM t WHERE id > $1", args: [0] });

    expect(res).toEqual({
      columns: ["id", "name", "n"],
      // The bigint string stays a string: the client converts no value.
      rows: [{ id: 1, name: "a", n: "9007199254740993" }, { id: 2, name: "b", n: null }],
      truncated: false,
    });
    const c = call(fetchMock);
    expect(c.url).toBe(`${BASE}/v1/_memory/sql/tenant/query`);
    expect(c.method).toBe("POST");
    expect(c.headers["Content-Type"]).toBe("application/json");
    expect(c.headers.Authorization).toBe("Bearer test-bearer");
    // scope rides the path and rows is client-side: neither is in the body.
    expect(c.body).toEqual({ statement: "SELECT id, name, n FROM t WHERE id > $1", args: [0] });
  });

  it("sends no args key when none are given and passes truncated through", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ columns: ["x"], rows: [[1]], truncated: true })]);
    const res = await client.sql.query({ scope: "user", statement: "SELECT 1 AS x" });
    expect(res.truncated).toBe(true);
    expect(call(fetchMock).url).toBe(`${BASE}/v1/_memory/sql/user/query`);
    expect(call(fetchMock).body).toEqual({ statement: "SELECT 1 AS x" });
  });

  it("returns the wire arrays unchanged with rows: arrays", async () => {
    const wire = { columns: ["id", "id"], rows: [[1, 2]], truncated: false };
    const { client } = makeClient([jsonResponse(wire)]);
    const res: SqlQueryResult<unknown[]> = await client.sql.query<unknown[]>({
      scope: "tenant",
      statement: "SELECT a.id, b.id FROM a, b",
      rows: "arrays",
    });
    expect(res).toEqual(wire);
  });

  it("keeps a column named __proto__ as an own field, not the row's prototype", async () => {
    const { client } = makeClient([jsonResponse({ columns: ["__proto__", "k"], rows: [[{ polluted: true }, 1]], truncated: false })]);
    const res = await client.sql.query({ scope: "tenant", statement: "SELECT 1" });
    const row = res.rows[0]!;
    expect(Object.getPrototypeOf(row)).toBe(Object.prototype);
    expect(Object.keys(row)).toEqual(["__proto__", "k"]);
    expect((row as { polluted?: boolean }).polluted).toBeUndefined();
  });

  it("types rows with the caller's Row parameter", async () => {
    type Item = { id: number; name: string };
    const { client } = makeClient([jsonResponse({ columns: ["id", "name"], rows: [[7, "x"]], truncated: false })]);
    const res = await client.sql.query<Item>({ scope: "tenant", statement: "SELECT id, name FROM items" });
    const name: string = res.rows[0]!.name;
    expect(name).toBe("x");
  });

  it("URL-encodes the scope path segment", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ columns: [], rows: [], truncated: false })]);
    await client.sql.query({ scope: "a/b?c" as SqlScope, statement: "SELECT 1" });
    expect(call(fetchMock).url).toBe(`${BASE}/v1/_memory/sql/a%2Fb%3Fc/query`);
  });
});

describe("client.sql.exec", () => {
  it("POSTs to the exec route and maps rows_affected to rowsAffected", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ rows_affected: 3 })]);
    const res = await client.sql.exec({ scope: "tenant", statement: "UPDATE t SET n = ? WHERE k = ?", args: [1, "x"] });
    expect(res).toEqual({ rowsAffected: 3 });
    const c = call(fetchMock);
    expect(c.url).toBe(`${BASE}/v1/_memory/sql/tenant/exec`);
    expect(c.method).toBe("POST");
    expect(c.body).toEqual({ statement: "UPDATE t SET n = ? WHERE k = ?", args: [1, "x"] });
  });
});

describe("client.sql.batch", () => {
  it("sends statements and read_only, and maps each result to camelCase with rows zipped", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({
        results: [{ rows_affected: 1 }, { columns: ["id", "v"], rows: [[1, { a: 1 }]], truncated: false }],
      }),
    ]);

    const res = await client.sql.batch({
      scope: "tenant",
      readOnly: false,
      statements: [
        { statement: "INSERT INTO h (id) VALUES ($1)", args: [1] },
        { statement: "SELECT id, v FROM h" },
      ],
    });

    const expected: SqlBatchResult[] = [
      { rowsAffected: 1 },
      { columns: ["id", "v"], rows: [{ id: 1, v: { a: 1 } }], truncated: false },
    ];
    expect(res).toEqual({ results: expected });
    const c = call(fetchMock);
    expect(c.url).toBe(`${BASE}/v1/_memory/sql/tenant/batch`);
    expect(c.body).toEqual({
      statements: [{ statement: "INSERT INTO h (id) VALUES ($1)", args: [1] }, { statement: "SELECT id, v FROM h" }],
      read_only: false,
    });
  });

  it("omits read_only when not given", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ results: [] })]);
    await client.sql.batch({ scope: "user", statements: [{ statement: "SELECT 1" }] });
    expect(call(fetchMock).body).toEqual({ statements: [{ statement: "SELECT 1" }] });
  });
});

describe("client.sql.schema", () => {
  it("GETs the schema route with no body and returns the tables", async () => {
    const schema: SqlSchema = {
      tables: [
        {
          name: "items",
          columns: [{ name: "id", type: "bigint", nullable: false, primary_key: true }],
          indexes: [{ name: "items_pkey", columns: ["id"], unique: true }],
        },
      ],
    };
    const { client, fetchMock } = makeClient([jsonResponse(schema)]);
    expect(await client.sql.schema({ scope: "tenant" })).toEqual(schema);
    const c = call(fetchMock);
    expect(c.url).toBe(`${BASE}/v1/_memory/sql/tenant/schema`);
    expect(c.method).toBe("GET");
    expect(c.body).toBeUndefined();
    expect(c.headers["Content-Type"]).toBeUndefined();
  });
});

describe("client.sql errors", () => {
  it("raises a unique violation (409) as LoomcycleSqlError with sqlstate 23505, not SessionBusyError", async () => {
    const code: SqlErrorCode = "sql_error";
    const { client } = makeClient([
      jsonResponse(
        { error: { code, message: 'duplicate key value violates unique constraint "items_pkey"', sqlstate: "23505" } },
        409,
      ),
    ]);
    const err = await client.sql.exec({ scope: "tenant", statement: "INSERT INTO items (id) VALUES ($1)", args: [1] }).catch((e: unknown) => e);

    expect(err).toBeInstanceOf(LoomcycleSqlError);
    expect(err).toBeInstanceOf(LoomcycleError);
    // A 409 body naming "session" would otherwise read as SessionBusyError.
    expect(err).not.toBeInstanceOf(SessionBusyError);
    const e = err as LoomcycleSqlError;
    expect(e.name).toBe("LoomcycleSqlError");
    expect(e.status).toBe(409);
    expect(e.code).toBe("sql_error");
    expect(e.sqlstate).toBe("23505");
    expect(e.statementIndex).toBeUndefined();
    expect(e.message).toBe('duplicate key value violates unique constraint "items_pkey"');
    expect(e.retryable).toBe(false);
  });

  it("carries the failing statement's index from a batch", async () => {
    const { client } = makeClient([
      jsonResponse({ error: { code: "sql_error", message: "null value", sqlstate: "23502", statement_index: 1 } }, 422),
    ]);
    const err = (await client.sql
      .batch({ scope: "tenant", statements: [{ statement: "SELECT 1" }, { statement: "INSERT INTO t VALUES (NULL)" }] })
      .catch((e: unknown) => e)) as LoomcycleSqlError;
    expect(err).toBeInstanceOf(LoomcycleSqlError);
    expect(err.status).toBe(422);
    expect(err.statementIndex).toBe(1);
    expect(err.sqlstate).toBe("23502");
  });

  it("keeps a statement index of 0", async () => {
    const { client } = makeClient([jsonResponse({ error: { code: "read_only", message: "read-only batch", statement_index: 0 } }, 403)]);
    const err = (await client.sql
      .batch({ scope: "tenant", readOnly: true, statements: [{ statement: "DELETE FROM t" }] })
      .catch((e: unknown) => e)) as LoomcycleSqlError;
    expect(err.code).toBe("read_only");
    expect(err.statementIndex).toBe(0);
  });

  it.each([
    ["invalid_statement", 400],
    ["scope_denied", 403],
    ["define_denied", 403],
    ["quota_exceeded", 413],
    ["timeout", 504],
    ["sqlmem_disabled", 503],
  ] as const)("raises %s (%i) as a non-retryable LoomcycleSqlError", async (code, status) => {
    const { client } = makeClient([jsonResponse({ error: { code, message: `refused: ${code}` } }, status)]);
    const err = (await client.sql.query({ scope: "tenant", statement: "SELECT 1" }).catch((e: unknown) => e)) as LoomcycleSqlError;
    expect(err).toBeInstanceOf(LoomcycleSqlError);
    expect(err.code).toBe(code);
    expect(err.status).toBe(status);
    expect(err.message).toBe(`refused: ${code}`);
    expect(err.sqlstate).toBeUndefined();
    // timeout is retryable on a decide() call; a slow statement is not.
    expect(err.retryable).toBe(false);
  });

  it("marks a serialization failure (40001) and a deadlock (40P01) retryable", async () => {
    for (const sqlstate of ["40001", "40P01"]) {
      const { client } = makeClient([jsonResponse({ error: { code: "sql_error", message: "conflict", sqlstate } }, 422)]);
      const err = (await client.sql.exec({ scope: "tenant", statement: "UPDATE t SET n = 1" }).catch((e: unknown) => e)) as LoomcycleSqlError;
      expect(err.retryable).toBe(true);
    }
  });

  it("falls back to the code when the error has no message", async () => {
    const { client } = makeClient([jsonResponse({ error: { code: "sqlmem_disabled" } }, 503)]);
    const err = (await client.sql.schema({ scope: "user" }).catch((e: unknown) => e)) as LoomcycleSqlError;
    expect(err.message).toBe("sqlmem_disabled");
  });

  it("routes a flat refusal made before the handler through the shared status table", async () => {
    const { client } = makeClient([
      jsonResponse({ code: "acl_denied", error: "denied", action: "read", resource: "sqlmem:tenant", reasons: [] }, 403),
      jsonResponse({ code: "bad_request", error: "malformed JSON body" }, 400),
    ]);
    const acl = await client.sql.query({ scope: "tenant", statement: "SELECT 1" }).catch((e: unknown) => e);
    expect(acl).toBeInstanceOf(AclDeniedError);
    expect(acl).not.toBeInstanceOf(LoomcycleSqlError);
    expect((acl as AclDeniedError).resource).toBe("sqlmem:tenant");

    const bad = await client.sql.exec({ scope: "tenant", statement: "x" }).catch((e: unknown) => e);
    expect(bad).toBeInstanceOf(InvalidArgumentError);
    expect((bad as InvalidArgumentError).code).toBe("bad_request");
  });

  it("routes a plain-text error through the shared status table", async () => {
    const { client } = makeClient([() => new Response("upstream gone", { status: 502 })]);
    const err = await client.sql.query({ scope: "tenant", statement: "SELECT 1" }).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(LoomcycleError);
    expect(err).not.toBeInstanceOf(LoomcycleSqlError);
    expect((err as LoomcycleError).status).toBe(502);
  });
});

describe("client.sql", () => {
  it("is one object per client", () => {
    const { client } = makeClient();
    expect(client.sql).toBe(client.sql);
  });
});
