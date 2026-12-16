// adapters/ts/tests/path-document.test.ts — v1.4.0: the RFC AL Path VFS
// (POST /v1/_path) and RFC AK Document (POST /v1/_document) tools on the
// wire. Mirror of the substrate-admin test patterns; both pass an
// op-discriminated input through verbatim and return the tool's result.

import { describe, expect, it } from "vitest";

import { jsonResponse, makeClient, errorResponse } from "./helpers.js";
import {
  InvalidArgumentError,
  AuthError,
  SubstrateToolRefusedError,
  UnavailableError,
} from "../src/index.js";
import type {
  DocumentRelatedResult,
  DocumentSearchFilter,
  DocumentSearchResult,
  DocumentToolInput,
  PathToolInput,
} from "../src/index.js";

describe("path", () => {
  it("posts JSON to /v1/_path and returns the ls envelope", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({ path: "/", entries: [] }),
    ]);

    const result = (await client.path({
      op: "ls",
      scope: "user",
      path: "/",
    })) as Record<string, unknown>;

    expect(result.path).toBe("/");
    expect(result.entries).toEqual([]);

    const call = fetchMock.mock.calls[0]!;
    expect(call[0]).toBe("http://test-loomcycle:8787/v1/_path");
    expect((call[1] as RequestInit).method).toBe("POST");
    const body = JSON.parse((call[1] as RequestInit).body as string);
    expect(body.op).toBe("ls");
    expect(body.scope).toBe("user");
  });

  it("sends ls counts and filters (RFC HA) and returns their fields", async () => {
    const answer = {
      path: "/kb",
      entries: [
        { name: "a", kind: "directory", full_path: "/kb/a", documents: 10000, documents_capped: true },
        { name: "b", kind: "document", full_path: "/kb/b", matched: true, documents: 0, has_children: true },
      ],
      filters: { name_contains: "arch", type: "Guide", status: "done" },
      type_expanded_to: ["Guide", "HowTo"],
    };
    const { client, fetchMock } = makeClient([jsonResponse(answer)]);
    const input: PathToolInput = {
      op: "ls",
      scope: "tenant",
      path: "/kb",
      with_counts: true,
      name_contains: "arch",
      type: "Guide",
      status: "done",
    };
    const result = await client.path(input);
    expect(result).toEqual(answer);
    const body = JSON.parse((fetchMock.mock.calls[0]![1] as RequestInit).body as string);
    expect(body).toEqual(input);
  });

  it("forwards bearer auth in the Authorization header", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ entries: [] })]);
    await client.path({ op: "ls", path: "/" });
    const headers = (fetchMock.mock.calls[0]![1] as RequestInit)
      .headers as Record<string, string>;
    expect(headers.Authorization).toBe("Bearer test-bearer");
  });

  it("appends scope_id + tenant as query params for browse-by-subject", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ path: "/", entries: [] })]);
    await client.path(
      { op: "ls", path: "/", scope: "user" },
      { scopeId: "u1", tenant: "acme" },
    );
    const call = fetchMock.mock.calls[0]!;
    expect(call[0]).toBe(
      "http://test-loomcycle:8787/v1/_path?scope_id=u1&tenant=acme",
    );
    // The browse override rides the URL, not the body.
    const body = JSON.parse((call[1] as RequestInit).body as string);
    expect(body.op).toBe("ls");
    expect(body.scope_id).toBeUndefined();
    expect(body.tenant).toBeUndefined();
  });

  it("omits the query string entirely when no browse opts are given", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ path: "/", entries: [] })]);
    await client.path({ op: "ls", path: "/", scope: "user" });
    // Regression guard: no browse override → URL is exactly /v1/_path (no `?`).
    expect(fetchMock.mock.calls[0]![0]).toBe("http://test-loomcycle:8787/v1/_path");
  });

  it("raises SubstrateToolRefusedError on 422 with code=tool_refused", async () => {
    const refusalBody = JSON.stringify({
      code: "tool_refused",
      tool: "Path",
      error: "rm: path has descendants — pass recursive:true",
    });
    const { client } = makeClient([
      () =>
        new Response(refusalBody, {
          status: 422,
          headers: { "Content-Type": "application/json" },
        }),
    ]);
    await expect(
      client.path({ op: "rm", path: "/docs" }),
    ).rejects.toBeInstanceOf(SubstrateToolRefusedError);
  });

  it("raises AuthError on 401", async () => {
    const { client } = makeClient([errorResponse(401, "invalid token")]);
    await expect(client.path({ op: "ls", path: "/" })).rejects.toBeInstanceOf(
      AuthError,
    );
  });
});

describe("document", () => {
  it("posts JSON to /v1/_document and returns the create envelope", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({ document_id: "d1", root_chunk_id: "c0", path: "/docs/launch" }),
    ]);

    const result = (await client.document({
      op: "create_document",
      scope: "user",
      title: "Launch plan",
      path: "/docs/launch",
    })) as Record<string, unknown>;

    expect(result.document_id).toBe("d1");
    expect(result.root_chunk_id).toBe("c0");

    const call = fetchMock.mock.calls[0]!;
    expect(call[0]).toBe("http://test-loomcycle:8787/v1/_document");
    expect((call[1] as RequestInit).method).toBe("POST");
    const body = JSON.parse((call[1] as RequestInit).body as string);
    expect(body.op).toBe("create_document");
    expect(body.title).toBe("Launch plan");
  });

  it("asks query_chunks for each chunk's own brief (RFC HA)", async () => {
    const answer = {
      chunks: [
        { id: "c0", document_id: "d1", title: "Guide", summary: { level: "document", brief: "A guide" } },
        { id: "c1", document_id: "d1", parent_id: "c0", title: "Setup", summary: { level: "branch", brief: "Setting up", stale: true } },
        { id: "c2", document_id: "d1", parent_id: "c1", title: "Step one" },
      ],
    };
    const { client, fetchMock } = makeClient([jsonResponse(answer)]);
    const input: DocumentToolInput = { op: "query_chunks", scope: "tenant", document_id: "d1", with_summary: true };
    expect(await client.document(input)).toEqual(answer);
    const body = JSON.parse((fetchMock.mock.calls[0]![1] as RequestInit).body as string);
    expect(body).toEqual(input);
  });

  it("passes the optimistic revision + fields through verbatim", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ updated: true })]);
    await client.document({
      op: "update_chunk",
      scope: "user",
      id: "c1",
      revision: 3,
      fields: { owner: "alice" },
    });
    const body = JSON.parse(
      (fetchMock.mock.calls[0]![1] as RequestInit).body as string,
    );
    expect(body.revision).toBe(3);
    expect(body.fields.owner).toBe("alice");
  });

  it("posts export_md with include_metadata through verbatim", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({ markdown: "# Launch plan\n" }),
    ]);
    const result = (await client.document({
      op: "export_md",
      document_id: "d1",
      include_metadata: false,
    })) as Record<string, unknown>;
    expect(result.markdown).toBe("# Launch plan\n");

    const call = fetchMock.mock.calls[0]!;
    expect(call[0]).toBe("http://test-loomcycle:8787/v1/_document");
    const body = JSON.parse((call[1] as RequestInit).body as string);
    expect(body.op).toBe("export_md");
    expect(body.document_id).toBe("d1");
    // An explicit false must survive (distinct from unset).
    expect(body.include_metadata).toBe(false);
  });

  it("types the search / related filter arguments and the filter echo", async () => {
    const echo: DocumentSearchFilter = {
      applied: { under_paths: ["/qg/norms"], types: ["norm.clause"], statuses: ["in_force"], as_of: 1747180800000000000 },
      matched_documents: 14,
      matched_chunks: 312,
      type_expanded_to: ["norm.clause", "norm.clause.transitional"],
      inverted: false,
    };
    const { client, fetchMock } = makeClient([
      jsonResponse({ chunks: [{ chunk_id: "c1", score: 0.8, rank_score: 0.03, document_id: "d1" }], filter: echo }),
      jsonResponse({ related: [], filter: { ...echo, matched_chunks: 0 } }),
    ]);
    const input: DocumentToolInput = {
      op: "search",
      query: "minimum capital",
      under_path: "/qg/norms",
      under_paths: ["/qg/decisions"],
      exclude_under_path: "/qg/reports",
      exclude_under_paths: ["/qg/passports/source"],
      document_ids: ["d1"],
      exclude_document_ids: ["d9"],
      type: "norm.clause",
      types: ["norm.annex"],
      status: "in_force",
      statuses: ["transitional"],
      tag: "regulator/nbu",
      tag_prefix: "regulator",
      as_of: 1747180800000000000,
    };
    const res = (await client.document(input)) as DocumentSearchResult;
    expect(res.filter?.matched_chunks).toBe(312);
    expect(res.chunks[0]!.chunk_id).toBe("c1");
    const body = JSON.parse((fetchMock.mock.calls[0]![1] as RequestInit).body as string);
    expect(body.under_paths).toEqual(["/qg/decisions"]);
    expect(body.exclude_document_ids).toEqual(["d9"]);
    expect(body.as_of).toBe(1747180800000000000);

    const rel = (await client.document({ op: "related", id: "c1", exclude_document_ids: ["d1"] })) as DocumentRelatedResult;
    expect(rel.related).toEqual([]);
    expect(rel.filter?.matched_chunks).toBe(0);
  });

  it("types a chunk's validity period on create/update and on search hits", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({ id: "c1", revision: 1 }),
      jsonResponse({ id: "c1", revision: 2 }),
      jsonResponse({ chunks: [{ chunk_id: "c1", score: 0.8, rank_score: 0.03, valid_at: 1704067200000000000 }] }),
    ]);
    const create: DocumentToolInput = {
      op: "create_chunk",
      document_id: "d1",
      title: "Clause 7 (2024 edition)",
      valid_at: 1704067200000000000,
      invalid_at: 1767225600000000000,
    };
    await client.document(create);
    // null clears an end on update_chunk, so it must survive serialisation.
    await client.document({ op: "update_chunk", id: "c1", revision: 1, invalid_at: null });
    const res = (await client.document({ op: "search", query: "reserves", as_of: 1748736000000000000 })) as DocumentSearchResult;
    expect(res.chunks[0]!.valid_at).toBe(1704067200000000000);
    expect(res.chunks[0]!.invalid_at).toBeUndefined();
    const createBody = JSON.parse((fetchMock.mock.calls[0]![1] as RequestInit).body as string);
    expect(createBody.invalid_at).toBe(1767225600000000000);
    const updateBody = JSON.parse((fetchMock.mock.calls[1]![1] as RequestInit).body as string);
    expect("invalid_at" in updateBody).toBe(true);
    expect(updateBody.invalid_at).toBeNull();
  });

  it("types graph_recall's body_chars and keeps an explicit 0", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ chunks: [], seeds: 0, hops: 1, truncated: false })]);
    const input: DocumentToolInput = { op: "graph_recall", seed_ids: ["c1"], body_chars: 0 };
    await client.document(input);
    const body = JSON.parse((fetchMock.mock.calls[0]![1] as RequestInit).body as string);
    // 0 asks for titles only; dropping it as falsy would ask for the default excerpts.
    expect(body.body_chars).toBe(0);
  });

  it("appends scope_id + tenant as query params for browse-by-subject", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ document_id: "d1" })]);
    await client.document(
      { op: "get_document", id: "d1", scope: "user" },
      { scopeId: "u1", tenant: "acme" },
    );
    expect(fetchMock.mock.calls[0]![0]).toBe(
      "http://test-loomcycle:8787/v1/_document?scope_id=u1&tenant=acme",
    );
  });

  it("raises UnavailableError on 503 (SQL Memory / connector unwired)", async () => {
    const { client } = makeClient([errorResponse(503, "connector not wired")]);
    await expect(
      client.document({ op: "create_document", title: "x" }),
    ).rejects.toBeInstanceOf(UnavailableError);
  });

  it("raises InvalidArgumentError on 400", async () => {
    const { client } = makeClient([errorResponse(400, "bad op")]);
    await expect(
      client.document({ op: "create_document" } as any),
    ).rejects.toBeInstanceOf(InvalidArgumentError);
  });
});

describe("findDuplicates", () => {
  it("posts find_duplicates with the set, basis and propose, and types the answer", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({
        pairs: [{
          copy_id: "d2", original_id: "d1", copy_root_id: "r2", original_root_id: "r1",
          copy_title: "Copy of Trip plan", original_title: "Trip plan",
          basis: "title", confidence: 0.7, statement_id: "s1", status: "proposed", ontology_valid: true,
        }],
        counts: { documents: 2, pairs: 1, sha256: 0, title: 1, proposed: 1, skipped_existing: 0, refused: 0 },
        truncated: false,
      }),
    ]);
    const res = await client.findDuplicates(
      { scope: "user", under_path: "/notes", basis: ["title"], propose: true },
      { tenant: "acme" },
    );
    expect(res.pairs[0]!.copy_id).toBe("d2");
    expect(res.pairs[0]!.statement_id).toBe("s1");
    expect(res.counts.proposed).toBe(1);
    const call = fetchMock.mock.calls[0]!;
    expect(call[0]).toBe("http://test-loomcycle:8787/v1/_document?tenant=acme");
    const body = JSON.parse((call[1] as RequestInit).body as string);
    expect(body).toEqual({ op: "find_duplicates", scope: "user", under_path: "/notes", basis: ["title"], propose: true });
  });
});

describe("clusterDocuments", () => {
  it("posts op cluster in the tenant scope with the inputs verbatim, and types the answer", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({
        lens: "plain", vectors: false, note: "no vectors are kept", dry_run: true,
        inputs: { lens: "plain", levels: 2, min_size: 3, runs: 5, seed: 7 },
        corpus: 0, clustered: 0, routed: 0,
        skipped: { no_annotation: 0, metadata_only: 0, no_vector: 0, unusable: 0, lens_zero: 0 },
        clusters: [], loose: 0,
      }),
    ]);
    const res = await client.clusterDocuments(
      { lens: "plain", levels: 2, k: [4], min_size: 3, seed: 7, dry_run: true },
      { tenant: "acme" },
    );
    expect(res.vectors).toBe(false);
    expect(res.inputs.runs).toBe(5);
    expect(res.draft).toBeUndefined();
    const call = fetchMock.mock.calls[0]!;
    expect(call[0]).toBe("http://test-loomcycle:8787/v1/_document?tenant=acme");
    const body = JSON.parse((call[1] as RequestInit).body as string);
    expect(body).toEqual({
      op: "cluster", scope: "tenant", lens: "plain", levels: 2, k: [4], min_size: 3, seed: 7, dry_run: true,
    });
  });

  it("a refused cluster raises SubstrateToolRefusedError", async () => {
    const body = JSON.stringify({
      code: "tool_refused",
      tool: "Document",
      error: "cluster: lens_unavailable: no lens of the Lenses section is named so",
    });
    const { client } = makeClient([
      () => new Response(body, { status: 422, headers: { "Content-Type": "application/json" } }),
    ]);
    await expect(client.clusterDocuments({ lens: "nosuch" })).rejects.toBeInstanceOf(SubstrateToolRefusedError);
  });
});

describe("clusterEdit", () => {
  it("posts op cluster_edit in the tenant scope with the edit verbatim, and types the answer", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({
        draft: "/taxonomies/.drafts/plain", document_id: "d1", action: "merge",
        clusters: [{ chunk_id: "c1", key: "1", title: "One", level: 1, size: 8, loose: 0 }],
        removed: ["c2"],
      }),
    ]);
    const res = await client.clusterEdit(
      { draft: "/taxonomies/.drafts/plain", action: "merge", from_ids: ["c2"], into_id: "c1" },
      { tenant: "acme" },
    );
    expect(res.clusters[0]!.size).toBe(8);
    expect(res.removed).toEqual(["c2"]);
    const call = fetchMock.mock.calls[0]!;
    expect(call[0]).toBe("http://test-loomcycle:8787/v1/_document?tenant=acme");
    const body = JSON.parse((call[1] as RequestInit).body as string);
    expect(body).toEqual({
      op: "cluster_edit", scope: "tenant", draft: "/taxonomies/.drafts/plain", action: "merge", from_ids: ["c2"], into_id: "c1",
    });
  });

  it("sends a split by k as one-entry k", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({ draft: "/taxonomies/.drafts/plain", document_id: "d1", action: "split", clusters: [] }),
    ]);
    await client.clusterEdit({ draft: "d1", action: "split", id: "c1", k: [2], seed: 3 });
    const body = JSON.parse((fetchMock.mock.calls[0]![1] as RequestInit).body as string);
    expect(body).toEqual({ op: "cluster_edit", scope: "tenant", draft: "d1", action: "split", id: "c1", k: [2], seed: 3 });
  });

  it("a refused cluster_edit raises SubstrateToolRefusedError", async () => {
    const body = JSON.stringify({
      code: "tool_refused",
      tool: "Document",
      error: "cluster_edit: lens_unavailable: plain (its basis was refitted since the draft); nothing was changed",
    });
    const { client } = makeClient([
      () => new Response(body, { status: 422, headers: { "Content-Type": "application/json" } }),
    ]);
    await expect(
      client.clusterEdit({ draft: "d1", action: "merge", from_ids: ["c2"], into_id: "c1" }),
    ).rejects.toBeInstanceOf(SubstrateToolRefusedError);
  });
});

describe("copyDocuments / moveDocuments", () => {
  it("copyDocuments posts copy_documents with the set and target verbatim", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({ scope: "user", to_scope: "tenant", dry_run: true, documents: [], counts: { documents: 0 }, refused: [], dangling: [], dangling_count: 0 }),
    ]);
    const res = await client.copyDocuments({ to_scope: "tenant", under_path: "/proj", path_map: { "/proj": "/kb/proj" } });
    expect(res.dry_run).toBe(true);
    const body = JSON.parse((fetchMock.mock.calls[0]![1] as RequestInit).body as string);
    expect(body).toEqual({ op: "copy_documents", to_scope: "tenant", under_path: "/proj", path_map: { "/proj": "/kb/proj" } });
    expect(fetchMock.mock.calls[0]![0]).toBe("http://test-loomcycle:8787/v1/_document");
  });

  it("moveDocuments posts move_documents with expect_count and dangling, and types the answer", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({
        scope: "user", to_scope: "tenant", dry_run: false,
        documents: [{ id: "d1", paths: ["/kb/proj/plan"] }],
        counts: { documents: 1, chunks: 3 }, refused: [], dangling: [], dangling_count: 0,
        moved: ["d1"], dropped: 0,
      }),
    ]);
    const res = await client.moveDocuments(
      { scope: "user", to_scope: "tenant", document_ids: ["d1"], dangling: "drop", dry_run: false, expect_count: 1 },
      { tenant: "acme" },
    );
    expect(res.moved).toEqual(["d1"]);
    expect(res.documents[0]!.new_id).toBeUndefined();
    const call = fetchMock.mock.calls[0]!;
    expect(call[0]).toBe("http://test-loomcycle:8787/v1/_document?tenant=acme");
    const body = JSON.parse((call[1] as RequestInit).body as string);
    expect(body).toEqual({
      op: "move_documents", scope: "user", to_scope: "tenant", document_ids: ["d1"],
      dangling: "drop", dry_run: false, expect_count: 1,
    });
  });

  it("a refused move raises SubstrateToolRefusedError", async () => {
    const body = JSON.stringify({
      code: "tool_refused",
      tool: "Document",
      error: "move_documents: expect_count is required with dry_run false",
    });
    const { client } = makeClient([
      () => new Response(body, { status: 422, headers: { "Content-Type": "application/json" } }),
    ]);
    await expect(client.moveDocuments({ to_scope: "tenant", under_path: "/proj", dry_run: false })).rejects.toBeInstanceOf(
      SubstrateToolRefusedError,
    );
  });
});

describe("annotations", () => {
  it("listAnnotations posts list_annotations in the tenant scope with its filters", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ annotations: [], next_cursor: "c/branch" })]);
    const res = await client.listAnnotations({ level: "branch", stale: true, limit: 5 });
    expect(res.next_cursor).toBe("c/branch");
    const body = JSON.parse((fetchMock.mock.calls[0]![1] as RequestInit).body as string);
    expect(body).toEqual({ op: "list_annotations", scope: "tenant", level: "branch", stale: true, limit: 5 });
  });

  it("annotate without a hash is an operator's manual annotation", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ annotation: { chunk_id: "c1", level: "path", folder: "/kb" } })]);
    const res = await client.annotate({ level: "path", path: "/kb", brief: "b", abstract: "a" });
    expect(res.annotation.folder).toBe("/kb");
    const body = JSON.parse((fetchMock.mock.calls[0]![1] as RequestInit).body as string);
    expect(body).toEqual({ op: "set_annotation", scope: "tenant", level: "path", path: "/kb", brief: "b", abstract: "a", manual: true });
  });

  it("annotate with a hash sends it and no manual flag", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ annotation: { chunk_id: "c1" } })]);
    await client.annotate({ id: "c1", brief: "b", abstract: "a", inputs_sha256: "abc", prompt_version: 1 });
    const body = JSON.parse((fetchMock.mock.calls[0]![1] as RequestInit).body as string);
    expect(body.manual).toBeUndefined();
    expect(body.inputs_sha256).toBe("abc");
  });

  it("getAnnotation posts get_annotation for a document", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ annotations: [] })]);
    await client.getAnnotation({ document_id: "d1" });
    const body = JSON.parse((fetchMock.mock.calls[0]![1] as RequestInit).body as string);
    expect(body).toEqual({ op: "get_annotation", scope: "tenant", document_id: "d1" });
  });
});

describe("restoreDocument / listDeletedDocuments (RFC HW)", () => {
  it("restoreDocument posts restore_document with the id, a new path or a chunk", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({ restored: true, document_id: "d1", chunks_restored: 3, paths: ["/notes/plan-2"] }),
      jsonResponse({ restored: true, document_id: "d1", chunk_id: "c9", chunks_restored: 2 }),
    ]);
    const res = await client.restoreDocument({ scope: "user", id: "d1", path: "/notes/plan-2" });
    expect(res.restored).toBe(true);
    expect(res.paths).toEqual(["/notes/plan-2"]);
    expect(JSON.parse((fetchMock.mock.calls[0]![1] as RequestInit).body as string)).toEqual({
      op: "restore_document", scope: "user", id: "d1", path: "/notes/plan-2",
    });
    const chunk = await client.restoreDocument({ scope: "tenant", chunk_id: "c9" }, { tenant: "acme" });
    expect(chunk.chunk_id).toBe("c9");
    expect(fetchMock.mock.calls[1]![0]).toBe("http://test-loomcycle:8787/v1/_document?tenant=acme");
    expect(JSON.parse((fetchMock.mock.calls[1]![1] as RequestInit).body as string)).toEqual({
      op: "restore_document", scope: "tenant", chunk_id: "c9",
    });
  });

  it("listDeletedDocuments posts list_deleted and types the window, the time left and the space held", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({
        documents: [{ document_id: "d1", title: "Plan", paths: ["/notes/plan"], deleted_at: 10, deleted_by: "alice",
          restorable_until: 20, chunk_count: 3, held_bytes: 1200 }],
        chunks: [{ chunk_id: "c9", document_id: "d2", title: "Old part", deleted_at: 11, deleted_by: "alice",
          restorable_until: 21, chunk_count: 2, held_bytes: 300 }],
        truncated: false, retention_days: 30, held_bytes: 1500,
      }),
    ]);
    const res = await client.listDeletedDocuments({ scope: "user", under_path: "/notes" });
    expect(res.retention_days).toBe(30);
    expect(res.held_bytes).toBe(1500);
    expect(res.documents[0]!.restorable_until).toBe(20);
    expect(res.chunks[0]!.held_bytes).toBe(300);
    expect(JSON.parse((fetchMock.mock.calls[0]![1] as RequestInit).body as string)).toEqual({
      op: "list_deleted", scope: "user", under_path: "/notes",
    });
  });
});
