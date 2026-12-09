import { describe, expect, it, vi } from "vitest";
import { LoomcycleClient } from "@loomcycle/client";
import { RequestError, assetFetchFromConnection } from "./createClient";
import { dataLayerFromClient } from "./dataLayer";
import {
  UNPLACED,
  appendPage,
  jsonGetFrom,
  ontologyPath,
  schemeTreePath,
  schemesFromOntology,
  type SchemeTreePage,
} from "./taxonomy";

const page = (over: Partial<SchemeTreePage>): SchemeTreePage => ({
  scheme: { name: "topics", chunk_id: "s", members: 3, unplaced: 1 },
  children: [],
  documents: [],
  ...over,
});

describe("scheme tree wire", () => {
  it("TestSchemeTreePath_CarriesNodeCursorLimitAndTenant", () => {
    const p = schemeTreePath(
      { scheme: "topics", node: "c1", after: "cur", limit: 50, includeProposed: true },
      { tenant: "acme", scopeId: "bob" },
    );
    const u = new URL(p, "http://x");
    expect(u.pathname).toBe("/v1/_ontology/schemes/tree");
    expect(Object.fromEntries(u.searchParams)).toEqual({
      scheme: "topics",
      node: "c1",
      after: "cur",
      limit: "50",
      include_proposed: "true",
      tenant: "acme",
    });
  });

  it("TestSchemeTreePath_TopLevelSendsNoNodeAndNoProposedFlag", () => {
    const u = new URL(schemeTreePath({ scheme: "a b" }), "http://x");
    expect([...u.searchParams.keys()]).toEqual(["scheme"]);
    expect(u.searchParams.get("scheme")).toBe("a b");
  });

  it("TestSchemeTreePath_UnplacedIsSentLiterally", () => {
    const u = new URL(schemeTreePath({ scheme: "topics", node: UNPLACED }), "http://x");
    expect(u.searchParams.get("node")).toBe("(unplaced)");
  });

  it("TestOntologyPath_OnlyTheTenantFocusIsSent", () => {
    expect(ontologyPath()).toBe("/v1/_ontology");
    expect(ontologyPath({ scopeId: "bob" })).toBe("/v1/_ontology");
    expect(ontologyPath({ tenant: "acme" })).toBe("/v1/_ontology?tenant=acme");
  });
});

describe("schemesFromOntology", () => {
  it("TestSchemesFromOntology_UnconfirmedOffersNothing", () => {
    expect(schemesFromOntology({ confirmed: false, schemes: [{ name: "topics" }] })).toEqual({
      confirmed: false,
      schemes: [],
    });
    expect(schemesFromOntology(undefined).schemes).toEqual([]);
  });

  it("TestSchemesFromOntology_SkipsRetiredAndNameless", () => {
    const got = schemesFromOntology({
      confirmed: true,
      schemes: [
        { name: "topics", meaning: "What it is about", concepts: [{}] },
        { name: "old", entry_status: "retired" },
        { name: "" },
        { name: "audience" },
      ],
    });
    expect(got).toEqual({
      confirmed: true,
      schemes: [{ name: "topics", meaning: "What it is about" }, { name: "audience" }],
    });
  });
});

describe("paging", () => {
  it("TestAppendPage_AddsFollowingRowsOnceAndTakesTheNewCursor", () => {
    const a = page({
      node: { tag: "t/a", name: "A", members: 4, direct_members: 2 },
      children: [{ chunk_id: "c1", tag: "t/a/1", name: "1", members: 1, direct_members: 1, has_children: false }],
      documents: [{ document_id: "d1", title: "One" }],
      next_cursor: "n1",
    });
    const b = page({
      documents: [{ document_id: "d1", title: "One" }, { document_id: "d2", title: "Two" }],
    });
    const got = appendPage(a, b);
    expect(got.documents.map((d) => d.document_id)).toEqual(["d1", "d2"]);
    expect(got.children.map((c) => c.chunk_id)).toEqual(["c1"]);
    expect(got.node?.name).toBe("A");
    expect(got.next_cursor).toBeUndefined();
  });
});

describe("jsonGetFrom", () => {
  const respond = (status: number, body: unknown) =>
    vi.fn(async () => new Response(JSON.stringify(body), { status, statusText: "x" }));

  it("TestJsonGet_RefusalCarriesStatusAndCode", async () => {
    const get = jsonGetFrom(respond(404, { code: "node_not_found", error: "no such concept" }));
    const e = (await get("/v1/_ontology/schemes/tree?scheme=t").catch((x: unknown) => x)) as RequestError;
    expect(e).toBeInstanceOf(RequestError);
    expect(e.status).toBe(404);
    expect(e.code).toBe("node_not_found");
    expect(e.message).toBe("no such concept");
  });

  it("TestJsonGet_NonJsonRefusalUsesTheStatusLine", async () => {
    const get = jsonGetFrom(vi.fn(async () => new Response("down", { status: 503, statusText: "Service Unavailable" })));
    const e = (await get("/x").catch((x: unknown) => x)) as RequestError;
    expect(e.status).toBe(503);
    expect(e.message).toBe("503 Service Unavailable");
  });
});

describe("dataLayerFromClient taxonomy ops", () => {
  it("TestDataLayer_TaxonomyOpsReadTheRoutesOverTheConnection", async () => {
    const seen: string[] = [];
    const fetchFn = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      seen.push(url);
      if (url.startsWith("/v1/_ontology/schemes/tree")) {
        return new Response(JSON.stringify(page({ children: [] })), { status: 200 });
      }
      return new Response(JSON.stringify({ confirmed: true, schemes: [{ name: "topics" }] }), { status: 200 });
    }) as unknown as typeof fetch;
    const conn = { baseUrl: "", fetch: fetchFn };
    const dl = dataLayerFromClient(
      new LoomcycleClient({ baseUrl: "", fetch: fetchFn }),
      assetFetchFromConnection(conn),
    );
    expect(await dl.ontologySchemes!({ tenant: "acme" })).toEqual({ confirmed: true, schemes: [{ name: "topics" }] });
    const got = await dl.ontologySchemeTree!({ scheme: "topics", node: "c1" });
    expect(got.scheme.name).toBe("topics");
    expect(seen).toEqual(["/v1/_ontology?tenant=acme", "/v1/_ontology/schemes/tree?scheme=topics&node=c1"]);
  });

  it("TestDataLayer_NoTaxonomyOpsWithoutARawGet", () => {
    const dl = dataLayerFromClient(new LoomcycleClient({ baseUrl: "" }));
    expect(dl.ontologySchemes).toBeUndefined();
    expect(dl.ontologySchemeTree).toBeUndefined();
  });
});
