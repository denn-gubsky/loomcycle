// Ontology subject operations: POST /v1/_ontology/subjects/merge and
// POST /v1/_ontology/subjects/principal.
import { describe, expect, it } from "vitest";

import { LoomcycleError, SessionBusyError } from "../src/index.js";
import type { OntologySchemeDocumentPlanRefusal, OntologySchemeMovePlanRefusal, OntologyTagMove, PlanOntologyResult } from "../src/index.js";
import { jsonResponse, makeClient } from "./helpers.js";

const result = {
  tenant: "acme",
  duplicate: { document_id: "d1", root_chunk_id: "r1", natural_key: "person:ada-king" },
  survivor: { document_id: "d2", root_chunk_id: "r2", natural_key: "person:ada-lovelace" },
  facts_moved: 2,
  statements_repointed: 1,
  statements_retired: 1,
  statements_left: 0,
};

describe("mergeSubjects", () => {
  it("POSTs {duplicate, survivor} and returns the result typed", async () => {
    const { client, fetchMock } = makeClient([jsonResponse(result)]);
    const res = await client.mergeSubjects("person:ada-king", "d2");
    expect(res.survivor.natural_key).toBe("person:ada-lovelace");
    expect(res.facts_moved).toBe(2);
    expect(res.not_announced).toBeUndefined();

    const call = fetchMock.mock.calls[0]!;
    expect(call[0]).toBe("http://test-loomcycle:8787/v1/_ontology/subjects/merge");
    expect(call[1]!.method).toBe("POST");
    expect(JSON.parse(call[1]!.body as string)).toEqual({ duplicate: "person:ada-king", survivor: "d2" });
  });

  it("passes an admin's tenant focus as ?tenant=", async () => {
    const { client, fetchMock } = makeClient([jsonResponse(result)]);
    await client.mergeSubjects("d1", "d2", { tenant: "globex" });
    expect(fetchMock.mock.calls[0]![0]).toBe("http://test-loomcycle:8787/v1/_ontology/subjects/merge?tenant=globex");
  });

  it("throws with the server's code on a refusal", async () => {
    const { client } = makeClient([
      jsonResponse({ code: "already_merged", error: "person:ada-king was already merged into another subject" }, 409),
    ]);
    const err = await client.mergeSubjects("d1", "d2").catch((e: unknown) => e);
    expect(err).toBeInstanceOf(LoomcycleError);
    expect((err as LoomcycleError).status).toBe(409);
    expect((err as LoomcycleError).code).toBe("already_merged");
  });
});

describe("bindSubjectPrincipal", () => {
  const bound = {
    tenant: "acme", document_id: "d1", root_chunk_id: "r1", natural_key: "person:ada",
    path: "/facts/ada", principal: "u-ada", changed: true,
  };

  it("POSTs {subject, principal} and returns the result typed", async () => {
    const { client, fetchMock } = makeClient([jsonResponse(bound)]);
    const res = await client.bindSubjectPrincipal("person:ada", "u-ada");
    expect(res.principal).toBe("u-ada");
    expect(res.changed).toBe(true);
    expect(res.previous).toBeUndefined();

    const call = fetchMock.mock.calls[0]!;
    expect(call[0]).toBe("http://test-loomcycle:8787/v1/_ontology/subjects/principal");
    expect(call[1]!.method).toBe("POST");
    expect(JSON.parse(call[1]!.body as string)).toEqual({ subject: "person:ada", principal: "u-ada" });
  });

  it("clears with an empty principal and passes an admin's tenant focus", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ ...bound, principal: "", previous: "u-ada" })]);
    const res = await client.bindSubjectPrincipal("d1", "", { tenant: "globex" });
    expect(res.previous).toBe("u-ada");
    expect(fetchMock.mock.calls[0]![0]).toBe("http://test-loomcycle:8787/v1/_ontology/subjects/principal?tenant=globex");
    expect(JSON.parse(fetchMock.mock.calls[0]![1]!.body as string)).toEqual({ subject: "d1", principal: "" });
  });

  it("throws with the server's code on a refusal", async () => {
    const { client } = makeClient([
      jsonResponse({ code: "binding_conflict", error: "principal \"u-ada\" is already bound to subject person:ada-king" }, 409),
    ]);
    const err = await client.bindSubjectPrincipal("person:ada-lovelace", "u-ada").catch((e: unknown) => e);
    expect(err).toBeInstanceOf(LoomcycleError);
    expect((err as LoomcycleError).status).toBe(409);
    expect((err as LoomcycleError).code).toBe("binding_conflict");
  });
});

describe("erasure bound subjects", () => {
  it("are typed on the report", async () => {
    const report = {
      tenant: "acme", subject: "u-ada",
      tier1_covered: { counts: {}, total: 0 }, tier2_uncovered: { counts: {}, total: 0 },
      tier3_residue: { rows: 0, scopes: [], sessions_examined: 0, truncated: false },
      access: { groups: [], lists: [], tokens: [] }, notes: [],
      bound_subjects: [{ document_id: "d1", natural_key: "person:ada", path: "/facts/ada" }],
      bound_subjects_withheld: 1,
    };
    const { client } = makeClient([jsonResponse(report)]);
    const rep = await client.erasureReport("u-ada");
    expect(rep.bound_subjects?.[0]?.natural_key).toBe("person:ada");
    expect(rep.bound_subjects_withheld).toBe(1);
  });
});

describe("planOntology", () => {
  const plan = {
    tenant: "acme",
    fingerprint: "a".repeat(64),
    content_version: "0123456789abcdef",
    changes: [{
      op: "delete",
      entry: { chunk_id: "c1", name: "Provision", section: "classes", kind: "class" },
      risk: "destroys",
      counts: { typed_documents: { n: 3, effect: "orphaned", tenant_scope: 1, other_scopes: 2, sample: ["d1"] } },
      subtree: [{ chunk_id: "c2", name: "Article", section: "classes", kind: "class" }],
    }],
    issues: [],
    new_issues: [],
    scopes_counted: 2,
    scopes_skipped: 0,
    complete: true,
  };

  it("posts changes and returns the plan", async () => {
    const { client, fetchMock } = makeClient([jsonResponse(plan)]);
    const res = await client.planOntology([
      { op: "delete", entry: "c1" },
      { op: "rename", entry: "c3", name: "refers_to" },
    ]);
    expect(res.changes[0]!.risk).toBe("destroys");
    expect(res.changes[0]!.counts["typed_documents"]!.other_scopes).toBe(2);
    expect(res.complete).toBe(true);
    expect(res.content_version).toBe("0123456789abcdef");

    const call = fetchMock.mock.calls[0]!;
    expect(call[0]).toBe("http://test-loomcycle:8787/v1/_ontology/plan");
    expect(call[1]!.method).toBe("POST");
    expect(JSON.parse(call[1]!.body as string)).toEqual({
      changes: [{ op: "delete", entry: "c1" }, { op: "rename", entry: "c3", name: "refers_to" }],
    });
  });

  it("posts a proposal item by its id and returns the proposal it plans", async () => {
    const proposed = { ...plan, changes: [{ ...plan.changes[0]!, op: "retire", proposal: "p1" }] };
    const { client, fetchMock } = makeClient([jsonResponse(proposed)]);
    const res = await client.planOntology([{ op: "proposal", id: "p1" }, { op: "retire", entry: "c1" }]);
    expect(res.changes[0]!.proposal).toBe("p1");
    expect(JSON.parse(fetchMock.mock.calls[0]![1]!.body as string)).toEqual({
      changes: [{ op: "proposal", id: "p1" }, { op: "retire", entry: "c1" }],
    });
  });

  it("posts a merge with into and returns its class_merge job", async () => {
    const merged = {
      ...plan,
      changes: [{ ...plan.changes[0]!, op: "merge", risk: "stales", job: { kind: "class_merge", steps: [], runnable: true, collisions_total: 0, scopes_not_counted: 0 } }],
    };
    const { client, fetchMock } = makeClient([jsonResponse(merged)]);
    const res = await client.planOntology([{ op: "merge", entry: "c1", into: "c5" }]);
    expect(res.changes[0]!.op).toBe("merge");
    expect(res.changes[0]!.job?.kind).toBe("class_merge");
    expect(JSON.parse(fetchMock.mock.calls[0]![1]!.body as string)).toEqual({
      changes: [{ op: "merge", entry: "c1", into: "c5" }],
    });
  });

  it("passes an admin's tenant focus as ?tenant=", async () => {
    const { client, fetchMock } = makeClient([jsonResponse(plan)]);
    await client.planOntology([{ op: "retire", entry: "c1" }], { tenant: "globex" });
    expect(fetchMock.mock.calls[0]![0]).toBe("http://test-loomcycle:8787/v1/_ontology/plan?tenant=globex");
  });

  it("throws with the server's code on a refusal", async () => {
    const { client } = makeClient([
      jsonResponse({ code: "entry_not_found", error: "changes[0]: no in-force entry c9" }, 404),
    ]);
    const err = await client.planOntology([{ op: "retire", entry: "c9" }]).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(LoomcycleError);
    expect((err as LoomcycleError).status).toBe(404);
    expect((err as LoomcycleError).code).toBe("entry_not_found");
  });
});

describe("a plan's refusal of a destructive ontology change", () => {
  it("a 409 plan_required naming a class Session is not a SessionBusyError", async () => {
    const { client } = makeClient([
      jsonResponse(
        {
          code: "plan_required",
          error:
            'update_chunk: plan_required: something rests on what this changes: rename of class "Session" (typed_documents 2 stale); it needs the fingerprint of a plan of the change (plan_fingerprint). Nothing was changed.',
          fingerprint: "ab12",
          tool: "Document",
        },
        409,
      ),
    ]);
    const err = await client
      .document({ op: "update_chunk", scope: "tenant", id: "c1", revision: 2, title: "Sitting" })
      .catch((x: unknown) => x);
    expect(err).not.toBeInstanceOf(SessionBusyError);
    expect(err).toBeInstanceOf(LoomcycleError);
    expect((err as LoomcycleError).code).toBe("plan_required");
    expect((err as LoomcycleError).status).toBe(409);
  });
});

describe("ontology releases", () => {
  const release = {
    seq: 2,
    content_version: "0123456789abcdef",
    fingerprint: "f".repeat(64),
    reason: "confirm",
    actor: "u-op",
    created_at: 1764000000000000000,
    entries: 12,
  };

  it("listOntologyReleases GETs the list and returns it typed", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({ tenant: "acme", releases: [release, { ...release, seq: 1, reason: "catch_up" }] }),
    ]);
    const res = await client.listOntologyReleases();
    expect(res.releases.map((r) => [r.seq, r.reason])).toEqual([[2, "confirm"], [1, "catch_up"]]);

    const call = fetchMock.mock.calls[0]!;
    expect(call[0]).toBe("http://test-loomcycle:8787/v1/_ontology/releases");
    expect(call[1]!.method).toBe("GET");
  });

  it("listOntologyReleases passes an admin's tenant focus as ?tenant=", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ tenant: "globex", releases: [] })]);
    await client.listOntologyReleases({ tenant: "globex" });
    expect(fetchMock.mock.calls[0]![0]).toBe("http://test-loomcycle:8787/v1/_ontology/releases?tenant=globex");
  });

  it("listOntologyReleases throws forbidden with its status", async () => {
    const { client } = makeClient([
      jsonResponse({ code: "forbidden", error: "reading ontology releases is for an admin or a tenant operator" }, 403),
    ]);
    const err = await client.listOntologyReleases().catch((e: unknown) => e);
    expect(err).toBeInstanceOf(LoomcycleError);
    expect((err as LoomcycleError).status).toBe(403);
    expect((err as LoomcycleError).code).toBe("forbidden");
  });

  it("getOntologyRelease GETs one release with its export_md", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({ tenant: "acme", release, export_md: "# Ontology\n" }),
    ]);
    const res = await client.getOntologyRelease(2, { tenant: "globex" });
    expect(res.release.seq).toBe(2);
    expect(res.export_md).toBe("# Ontology\n");
    expect(res.plan_summary).toBeUndefined();
    expect(fetchMock.mock.calls[0]![0]).toBe("http://test-loomcycle:8787/v1/_ontology/releases/2?tenant=globex");
    expect(fetchMock.mock.calls[0]![1]!.method).toBe("GET");
  });

  it("getOntologyRelease throws release_not_found with its status", async () => {
    const { client } = makeClient([
      jsonResponse({ code: "release_not_found", error: "no complete release 9" }, 404),
    ]);
    const err = await client.getOntologyRelease(9).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(LoomcycleError);
    expect((err as LoomcycleError).status).toBe(404);
    expect((err as LoomcycleError).code).toBe("release_not_found");
  });

  const diff = {
    tenant: "acme",
    from: { seq: 2, content_version: "0123456789abcdef" },
    to: { current: true, content_version: "fedcba9876543210" },
    changes: [{
      chunk_id: "c1",
      kind: "class",
      change: "changed",
      changed: ["renamed", "meaning"],
      before: { name: "event", meaning: "a thing that happened", directives: {} },
      after: { name: "incident", meaning: "an unplanned event", directives: {} },
    }],
    issues: [],
  };

  it("diffOntologyReleases defaults to=current and returns the changes typed", async () => {
    const { client, fetchMock } = makeClient([jsonResponse(diff)]);
    const res = await client.diffOntologyReleases(2);
    expect(res.to.current).toBe(true);
    expect(res.changes[0]!.changed).toEqual(["renamed", "meaning"]);
    expect(res.changes[0]!.after?.name).toBe("incident");
    expect(fetchMock.mock.calls[0]![0]).toBe("http://test-loomcycle:8787/v1/_ontology/releases/diff?from=2&to=current");
    expect(fetchMock.mock.calls[0]![1]!.method).toBe("GET");
  });

  it("diffOntologyReleases sends a release number as to and an admin's tenant focus", async () => {
    const { client, fetchMock } = makeClient([jsonResponse(diff)]);
    await client.diffOntologyReleases(1, 3, { tenant: "globex" });
    expect(fetchMock.mock.calls[0]![0]).toBe(
      "http://test-loomcycle:8787/v1/_ontology/releases/diff?from=1&to=3&tenant=globex",
    );
  });

  it("diffOntologyReleases throws invalid_request with its status", async () => {
    const { client } = makeClient([
      jsonResponse({ code: "invalid_request", error: "from must be a release's sequence number, a positive integer" }, 400),
    ]);
    const err = await client.diffOntologyReleases(0).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(LoomcycleError);
    expect((err as LoomcycleError).status).toBe(400);
    expect((err as LoomcycleError).code).toBe("invalid_request");
  });
});

describe("ontology job", () => {
  const job = {
    id: "j1",
    kind: "concept_retag",
    entry: "c1",
    from: ["topics/risk"],
    to: "topics/reporting/risk",
    to_tags: ["topics/reporting/risk"],
    state: "running",
    step: "document_tags",
    done: { chunk_tags: 4 },
    remaining: 7,
    scope: "user",
    scopes_done: 1,
    scopes_total: 3,
    created_at: 1764000000000000000,
    updated_at: 1764000000000000001,
  };

  it("getOntologyJob GETs the job and returns it typed", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ tenant: "acme", job })]);
    const res = await client.getOntologyJob();
    expect(res.job?.state).toBe("running");
    expect(res.job?.to_tags).toEqual(["topics/reporting/risk"]);
    expect(res.job?.scopes_total).toBe(3);
    expect(fetchMock.mock.calls[0]![0]).toBe("http://test-loomcycle:8787/v1/_ontology/job");
    expect(fetchMock.mock.calls[0]![1]!.method).toBe("GET");
  });

  it("getOntologyJob passes an admin's tenant focus and reads no job as null", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ tenant: "globex", job: null })]);
    const res = await client.getOntologyJob({ tenant: "globex" });
    expect(res.job).toBeNull();
    expect(fetchMock.mock.calls[0]![0]).toBe("http://test-loomcycle:8787/v1/_ontology/job?tenant=globex");
  });

  it("getOntologySchemeConcepts GETs one page of a scheme from the cursor given", async () => {
    const page = {
      scheme: "Topics",
      document_id: "doc-onto",
      content_version: "c1",
      total: 501,
      concepts: [{ scheme: "Topics", name: "Risk", path: ["Risk"], tag: "topics/risk", chunk_id: "k501" }],
    };
    const { client, fetchMock } = makeClient([jsonResponse(page)]);
    const res = await client.getOntologySchemeConcepts("Topics", { after: "k500", limit: 100, tenant: "globex" });
    expect(res.total).toBe(501);
    expect(res.next).toBeUndefined();
    expect(res.concepts[0]!.tag).toBe("topics/risk");
    expect(fetchMock.mock.calls[0]![0]).toBe(
      "http://test-loomcycle:8787/v1/_ontology/schemes/concepts?scheme=Topics&after=k500&limit=100&tenant=globex",
    );
    expect(fetchMock.mock.calls[0]![1]!.method).toBe("GET");
  });

  it("resumeOntologyJob POSTs the job's id and returns the job as the slice left it", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ tenant: "acme", job: { ...job, state: "done" } })]);
    const res = await client.resumeOntologyJob({ id: "j1", tenant: "globex" });
    expect(res.job?.state).toBe("done");
    const call = fetchMock.mock.calls[0]!;
    expect(call[0]).toBe("http://test-loomcycle:8787/v1/_ontology/job/resume?tenant=globex");
    expect(call[1]!.method).toBe("POST");
    expect(JSON.parse(call[1]!.body as string)).toEqual({ id: "j1" });
  });

  it("resumeOntologyJob requires the job's id", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({ code: "invalid_body", error: "a resume needs the job's id" }, 400),
    ]);
    // The type requires the id; the server refuses an empty one.
    const typeCheckOnly = (c: typeof client) => {
      // @ts-expect-error id is required
      void c.resumeOntologyJob();
      // @ts-expect-error id is required
      void c.resumeOntologyJob({ tenant: "acme" });
    };
    void typeCheckOnly;
    const err = await client.resumeOntologyJob({ id: "" }).catch((e: unknown) => e);
    expect(JSON.parse(fetchMock.mock.calls[0]![1]!.body as string)).toEqual({ id: "" });
    expect((err as LoomcycleError).status).toBe(400);
    expect((err as LoomcycleError).code).toBe("invalid_body");
  });

  it("resumeOntologyJob throws job_busy with its status", async () => {
    const { client } = makeClient([
      jsonResponse({ code: "job_busy", error: "a class rename or concept move is being checked or carried out right now" }, 409),
    ]);
    const err = await client.resumeOntologyJob({ id: "j1" }).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(LoomcycleError);
    expect((err as LoomcycleError).status).toBe(409);
    expect((err as LoomcycleError).code).toBe("job_busy");
  });

  it("refitLensMap POSTs the lens and returns what the refit did", async () => {
    const answer = {
      tenant: "acme", lens: "shape", status: "fitted", model: "fake/m1",
      version: 2, lens_version: 1, documents: 16, placed: 16, removed: 0,
    };
    const { client, fetchMock } = makeClient([jsonResponse(answer)]);
    const res = await client.refitLensMap({ lens: "shape", tenant: "globex" });
    expect(res).toEqual(answer);
    const call = fetchMock.mock.calls[0]!;
    expect(call[0]).toBe("http://test-loomcycle:8787/v1/_ontology/lenses/refit?tenant=globex");
    expect(call[1]!.method).toBe("POST");
    expect(JSON.parse(call[1]!.body as string)).toEqual({ lens: "shape" });
  });

  it("refitLensMap throws lens_unavailable with its status", async () => {
    const { client } = makeClient([
      jsonResponse({ code: "lens_unavailable", error: "lens shape: no basis is fitted for the embed model yet" }, 409),
    ]);
    const typeCheckOnly = (c: typeof client) => {
      // @ts-expect-error lens is required
      void c.refitLensMap({ tenant: "acme" });
    };
    void typeCheckOnly;
    const err = await client.refitLensMap({ lens: "shape" }).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(LoomcycleError);
    expect((err as LoomcycleError).status).toBe(409);
    expect((err as LoomcycleError).code).toBe("lens_unavailable");
  });

  it("planOntology carries a planned class rename's job block", async () => {
    const plan = {
      tenant: "acme",
      fingerprint: "f".repeat(64),
      changes: [{
        op: "rename",
        entry: { chunk_id: "c1", name: "Bulletin", section: "classes", kind: "class" },
        risk: "stales",
        counts: {},
        job: {
          steps: [{ name: "documents_type", tenant_scope: 2, other_scopes: 5 }],
          runnable: true,
          collisions_total: 0,
          scopes_not_counted: 0,
          running: job,
        },
      }],
      issues: [],
      new_issues: [],
      scopes_counted: 2,
      scopes_skipped: 0,
      complete: true,
    };
    const { client } = makeClient([jsonResponse(plan)]);
    const res = await client.planOntology([{ op: "rename", entry: "c1", name: "Circular" }]);
    expect(res.changes[0]!.job?.steps[0]!.other_scopes).toBe(5);
    expect(res.changes[0]!.job?.running?.kind).toBe("concept_retag");
  });

  it("planOntology carries a planned concept move's re-tag job block", async () => {
    const plan = {
      tenant: "acme",
      fingerprint: "f".repeat(64),
      changes: [{
        op: "move",
        entry: { chunk_id: "c1", name: "Risk", section: "schemes", kind: "concept" },
        risk: "stales",
        counts: {},
        job: {
          kind: "concept_retag",
          tag_moves: [{ from: "topics/risk", to: "topics/reporting/risk" }],
          steps: [{ name: "document_tags", tenant_scope: 1, other_scopes: 2 }],
          runnable: true,
          collisions_total: 0,
          scopes_not_counted: 0,
        },
      }],
      issues: [],
      new_issues: [],
      scopes_counted: 2,
      scopes_skipped: 0,
      complete: true,
    };
    const { client } = makeClient([jsonResponse(plan)]);
    const res = await client.planOntology([{ op: "move", entry: "c1", parent: "c2" }]);
    const job = res.changes[0]!.job;
    expect(job?.kind).toBe("concept_retag");
    const moves: OntologyTagMove[] = job?.tag_moves ?? [];
    expect(moves).toEqual([{ from: "topics/risk", to: "topics/reporting/risk" }]);
  });
});

describe("ontology rollback", () => {
  const report = {
    tenant: "acme",
    rollback: {
      release: 2,
      release_content_version: "aaaaaaaaaaaaaaaa",
      content_version: "aaaaaaaaaaaaaaaa",
      matches: true,
      risk: "none",
      applied: [{ op: "add", entry: "c2", name: "Ledger", new_id: "c9" }],
      rollback_release: 3,
    },
  };

  it("planOntology sends a release change and reads the release each change carries", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({
      tenant: "acme",
      fingerprint: "f".repeat(64),
      changes: [{ op: "unretire", entry: { chunk_id: "c1", name: "Memo", section: "classes", kind: "class" }, risk: "none", counts: {}, release: 2 }],
      issues: [],
      new_issues: [],
      scopes_counted: 0,
      scopes_skipped: 0,
      complete: true,
    })]);
    const res = await client.planOntology([{ op: "release", seq: 2 }]);
    expect(res.changes[0]!.release).toBe(2);
    expect(JSON.parse(fetchMock.mock.calls[0]![1]!.body as string)).toEqual({ changes: [{ op: "release", seq: 2 }] });
  });

  it("rollbackOntology POSTs seq and the plan's fingerprint and returns the report typed", async () => {
    const { client, fetchMock } = makeClient([jsonResponse(report)]);
    const res = await client.rollbackOntology(2, "f".repeat(64), { tenant: "globex" });
    expect(res.rollback.matches).toBe(true);
    expect(res.rollback.applied[0]!.new_id).toBe("c9");
    const call = fetchMock.mock.calls[0]!;
    expect(call[0]).toBe("http://test-loomcycle:8787/v1/_ontology/rollback?tenant=globex");
    expect(call[1]!.method).toBe("POST");
    expect(JSON.parse(call[1]!.body as string)).toEqual({ seq: 2, plan_fingerprint: "f".repeat(64) });
  });

  it("rollbackOntology sends run_questions only when asked and reads questions_run typed", async () => {
    const run = (result: "pass" | "fail") => ({
      ran: 1, pass: result === "pass" ? 1 : 0, fail: result === "fail" ? 1 : 0, unresolved: 0, not_run: 0,
      complete: true, top_documents: 10, backend: "in_process", issues: [],
      questions: [{
        chunk_id: "q1", question: "Who approves leave?", result,
        sources: [{ form: "path" as const, value: "/kb/leave", document_id: "d1", rank: result === "pass" ? 2 : 12 }],
        out_of_force: false, would_fail: false,
      }],
    });
    const { client, fetchMock } = makeClient([
      jsonResponse({
        ...report,
        questions_run: {
          before: run("pass"), after: run("fail"),
          stopped_passing: [{ chunk_id: "q1", question: "Who approves leave?", result: "fail" }],
        },
      }),
      jsonResponse(report),
    ]);
    const res = await client.rollbackOntology(2, "f".repeat(64), { runQuestions: true });
    expect(JSON.parse(fetchMock.mock.calls[0]![1]!.body as string)).toEqual({
      seq: 2, plan_fingerprint: "f".repeat(64), run_questions: true,
    });
    expect(res.questions_run!.stopped_passing[0]!.result).toBe("fail");
    expect(res.questions_run!.before.questions[0]!.sources[0]!.rank).toBe(2);
    expect(res.questions_run!.after!.fail).toBe(1);

    const plain = await client.rollbackOntology(2, "f".repeat(64), { runQuestions: false });
    expect(JSON.parse(fetchMock.mock.calls[1]![1]!.body as string)).toEqual({ seq: 2, plan_fingerprint: "f".repeat(64) });
    expect(plain.questions_run).toBeUndefined();
  });

  it("planOntology sends run_questions only when asked and reads questions typed", async () => {
    const plan = {
      tenant: "acme", fingerprint: "f".repeat(64), changes: [], issues: [], new_issues: [],
      scopes_counted: 0, scopes_skipped: 0, complete: true,
    };
    const { client, fetchMock } = makeClient([
      jsonResponse({
        ...plan,
        questions: {
          ran: 1, pass: 1, fail: 0, unresolved: 0, not_run: 0, complete: true, top_documents: 10,
          backend: "in_process", issues: [],
          questions: [{
            chunk_id: "q1", question: "Who approves leave?", result: "pass",
            sources: [{ form: "path", value: "/kb/leave", document_id: "d1", rank: 2, out_of_force: true }],
            out_of_force: true, would_fail: true,
          }],
        },
      }),
      jsonResponse(plan),
    ]);
    const res = await client.planOntology([], { runQuestions: true });
    expect(JSON.parse(fetchMock.mock.calls[0]![1]!.body as string)).toEqual({ changes: [], run_questions: true });
    expect(res.questions!.questions[0]!.would_fail).toBe(true);
    expect(res.questions!.questions[0]!.sources[0]!.rank).toBe(2);

    const plain = await client.planOntology([{ op: "retire", entry: "c1" }]);
    expect(JSON.parse(fetchMock.mock.calls[1]![1]!.body as string)).toEqual({ changes: [{ op: "retire", entry: "c1" }] });
    expect(plain.questions).toBeUndefined();
  });

  it("acceptOntologyChange POSTs an accept of the chunk and reads change_accepted and questions_run typed", async () => {
    const run = {
      ran: 1, pass: 1, fail: 0, unresolved: 0, not_run: 0, complete: true, top_documents: 10,
      backend: "in_process", issues: [], questions: [],
    };
    const accepted = {
      proposal: "p1", target: "c1", target_name: "Memo", kind: "class", op: "retire",
      applied: ["retire"], risk: "none", complete: true,
    };
    const { client, fetchMock } = makeClient([
      jsonResponse({
        tenant: "acme", confirmed: true, change_accepted: accepted,
        questions_run: { before: run, after: run, stopped_passing: [] },
      }),
      jsonResponse({ tenant: "acme", change_accepted: accepted }),
    ]);
    const res = await client.acceptOntologyChange("p1", { planFingerprint: "f".repeat(64), runQuestions: true, tenant: "globex" });
    const call = fetchMock.mock.calls[0]!;
    expect(call[0]).toBe("http://test-loomcycle:8787/v1/_ontology/proposals?tenant=globex");
    expect(call[1]!.method).toBe("POST");
    expect(JSON.parse(call[1]!.body as string)).toEqual({
      chunk_id: "p1", action: "accept", plan_fingerprint: "f".repeat(64), run_questions: true,
    });
    expect(res.change_accepted!.applied).toEqual(["retire"]);
    expect(res.questions_run!.after!.pass).toBe(1);

    const plain = await client.acceptOntologyChange("p1");
    expect(JSON.parse(fetchMock.mock.calls[1]![1]!.body as string)).toEqual({ chunk_id: "p1", action: "accept" });
    expect(plain.questions_run).toBeUndefined();
  });

  it("acceptOntologyChange sends margins and reads a scheme accept's placements job", async () => {
    const { client, fetchMock } = makeClient([
      jsonResponse({
        tenant: "acme", confirmed: true,
        scheme_accepted: { scheme: "Stances", concepts: 2, warnings: [], job: "j1" },
      }),
    ]);
    const res = await client.acceptOntologyChange("p1", { margins: { "2": 0.05, "1": null } });
    expect(JSON.parse(fetchMock.mock.calls[0]![1]!.body as string)).toEqual({
      chunk_id: "p1", action: "accept", margins: { "2": 0.05, "1": null },
    });
    expect(res.scheme_accepted!.job).toBe("j1");
  });

  it("acceptOntologyChange throws plan_required with the server's code", async () => {
    const { client } = makeClient([
      jsonResponse({ code: "plan_required", error: "accept: plan_required: …", fingerprint: "e".repeat(64) }, 409),
    ]);
    const err = await client.acceptOntologyChange("p1").catch((e: unknown) => e);
    expect(err).toBeInstanceOf(LoomcycleError);
    expect((err as LoomcycleError).status).toBe(409);
    expect((err as LoomcycleError).code).toBe("plan_required");
  });

  it("rollbackOntology throws plan_stale with the current fingerprint in its body", async () => {
    const { client } = makeClient([
      jsonResponse({ code: "plan_stale", error: "rollback: plan_stale: …", fingerprint: "e".repeat(64) }, 409),
    ]);
    const err = await client.rollbackOntology(2, "f".repeat(64)).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(LoomcycleError);
    expect((err as LoomcycleError).status).toBe(409);
    expect((err as LoomcycleError).code).toBe("plan_stale");
    expect(JSON.parse((err as LoomcycleError).bodyText!).fingerprint).toBe("e".repeat(64));
  });
});

describe("ontology scheme move", () => {
  const moved = {
    tenant: "acme",
    move: {
      scheme: { chunk_id: "s1", name: "Topics", section: "schemes", kind: "scheme" },
      to: "document",
      from_document: "d-onto",
      to_document: "d-new",
      document_created: true,
      concepts: 4,
      chunks: 6,
      content_version_before: "aaaa",
      content_version: "bbbb",
      release: 7,
    },
  };
  const plan: PlanOntologyResult = {
    tenant: "acme",
    fingerprint: "e".repeat(64),
    changes: [{ op: "move_scheme", entry: { chunk_id: "s1", name: "Topics", section: "schemes", kind: "scheme" }, risk: "none", counts: {} }],
    issues: [],
    new_issues: [],
    scopes_counted: 0,
    scopes_skipped: 0,
    complete: true,
  };

  it("planOntology sends a move_scheme change", async () => {
    const { client, fetchMock } = makeClient([jsonResponse(plan)]);
    await client.planOntology([{ op: "move_scheme", entry: "s1", parent: "d-new" }]);
    expect(JSON.parse(fetchMock.mock.calls[0]![1]!.body as string)).toEqual({
      changes: [{ op: "move_scheme", entry: "s1", parent: "d-new" }],
    });
  });

  it("moveOntologyScheme POSTs the scheme, direction, document and fingerprint and returns the move typed", async () => {
    const { client, fetchMock } = makeClient([jsonResponse(moved)]);
    const res = await client.moveOntologyScheme("Topics", "document", {
      documentId: "d-new", planFingerprint: "f".repeat(64), tenant: "globex",
    });
    expect(res.move.to_document).toBe("d-new");
    expect(res.move.scheme.chunk_id).toBe("s1");
    expect(res.move.chunks).toBe(6);
    const call = fetchMock.mock.calls[0]!;
    expect(call[0]).toBe("http://test-loomcycle:8787/v1/_ontology/schemes/move?tenant=globex");
    expect(call[1]!.method).toBe("POST");
    expect(JSON.parse(call[1]!.body as string)).toEqual({
      scheme: "Topics", to: "document", document_id: "d-new", fingerprint: "f".repeat(64),
    });
  });

  it("moveOntologyScheme sends only the scheme and direction when nothing else is given", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ ...moved, move: { ...moved.move, to: "inline" } })]);
    await client.moveOntologyScheme("s1", "inline");
    const call = fetchMock.mock.calls[0]!;
    expect(call[0]).toBe("http://test-loomcycle:8787/v1/_ontology/schemes/move");
    expect(JSON.parse(call[1]!.body as string)).toEqual({ scheme: "s1", to: "inline" });
  });

  it.each(["plan_required", "plan_stale"])(
    "moveOntologyScheme throws %s with the current fingerprint and plan in its body",
    async (code) => {
      const { client } = makeClient([
        jsonResponse({ code, error: `move: ${code}`, fingerprint: "e".repeat(64), plan }, 409),
      ]);
      const err = await client.moveOntologyScheme("Topics", "document").catch((e: unknown) => e);
      expect(err).toBeInstanceOf(LoomcycleError);
      expect((err as LoomcycleError).status).toBe(409);
      expect((err as LoomcycleError).code).toBe(code);
      const body = JSON.parse((err as LoomcycleError).bodyText!) as OntologySchemeMovePlanRefusal;
      expect(body.fingerprint).toBe("e".repeat(64));
      expect(body.plan.changes[0]!.op).toBe("move_scheme");
    },
  );

  it.each([
    [409, "scheme_move_refused"],
    [422, "invalid_request"],
    [404, "entry_not_found"],
  ])("moveOntologyScheme throws %i %s", async (status, code) => {
    const { client } = makeClient([jsonResponse({ code, error: "refused" }, status)]);
    const err = await client.moveOntologyScheme("Topics", "inline").catch((e: unknown) => e);
    expect(err).toBeInstanceOf(LoomcycleError);
    expect((err as LoomcycleError).status).toBe(status);
    expect((err as LoomcycleError).code).toBe(code);
  });
});

describe("ontology scheme document", () => {
  const made = {
    scheme: "topics",
    document_id: "d-new",
    path: "/ontology-schemes/topics",
    content_version: "bbbb",
  };

  it("createOntologySchemeDocument POSTs the scheme, title, path and fingerprint and returns the document typed", async () => {
    const { client, fetchMock } = makeClient([jsonResponse(made)]);
    const res = await client.createOntologySchemeDocument("topics", {
      title: "Topics", path: "/t", planFingerprint: "f".repeat(64), tenant: "globex",
    });
    expect(res.document_id).toBe("d-new");
    expect(res.path).toBe("/ontology-schemes/topics");
    expect(res.content_version).toBe("bbbb");
    const call = fetchMock.mock.calls[0]!;
    expect(call[0]).toBe("http://test-loomcycle:8787/v1/_ontology/schemes/document?tenant=globex");
    expect(call[1]!.method).toBe("POST");
    expect(JSON.parse(call[1]!.body as string)).toEqual({
      scheme: "topics", title: "Topics", path: "/t", fingerprint: "f".repeat(64),
    });
  });

  it("createOntologySchemeDocument sends only the scheme when nothing else is given", async () => {
    const { client, fetchMock } = makeClient([jsonResponse(made)]);
    await client.createOntologySchemeDocument("topics");
    const call = fetchMock.mock.calls[0]!;
    expect(call[0]).toBe("http://test-loomcycle:8787/v1/_ontology/schemes/document");
    expect(JSON.parse(call[1]!.body as string)).toEqual({ scheme: "topics" });
  });

  it.each(["plan_required", "plan_stale"])(
    "createOntologySchemeDocument throws %s with the current fingerprint in its body",
    async (code) => {
      const { client } = makeClient([
        jsonResponse({ code, error: `entry: ${code}`, fingerprint: "e".repeat(64) }, 409),
      ]);
      const err = await client.createOntologySchemeDocument("topics").catch((e: unknown) => e);
      expect(err).toBeInstanceOf(LoomcycleError);
      expect((err as LoomcycleError).status).toBe(409);
      expect((err as LoomcycleError).code).toBe(code);
      const body = JSON.parse((err as LoomcycleError).bodyText!) as OntologySchemeDocumentPlanRefusal;
      expect(body.fingerprint).toBe("e".repeat(64));
    },
  );

  it.each([
    [404, "scheme_not_found"],
    [409, "scheme_not_empty"],
    [409, "scheme_has_document"],
    [400, "invalid_body"],
    [422, "document_refused"],
    [403, "forbidden"],
  ])("createOntologySchemeDocument throws %i %s", async (status, code) => {
    const { client } = makeClient([jsonResponse({ code, error: "refused" }, status)]);
    const err = await client.createOntologySchemeDocument("topics").catch((e: unknown) => e);
    expect(err).toBeInstanceOf(LoomcycleError);
    expect((err as LoomcycleError).status).toBe(status);
    expect((err as LoomcycleError).code).toBe(code);
  });
});

describe("ontologyPlacements", () => {
  const answer = {
    tenant: "acme",
    scheme: "topics",
    dry_run: true,
    results: [
      { index: 0, document_id: "d1", add: "topics/b", remove: "topics/a", outcome: "moved", add_outcome: "added", remove_outcome: "removed", statement_id: "e1" },
      { index: 1, document_id: "d2", add: "topics/b", outcome: "refused", reason: "not_projected" },
    ],
    counts: { moved: 1, refused: 1 },
  };

  it("POSTs the scheme, the changes and dry_run, and returns the outcomes typed", async () => {
    const { client, fetchMock } = makeClient([jsonResponse(answer)]);
    const res = await client.ontologyPlacements(
      "topics",
      [{ document_id: "d1", add: "topics/b", remove: "topics/a" }, { document_id: "d2", add: "topics/b" }],
      { dryRun: true, tenant: "globex" },
    );
    expect(res.results[0]!.outcome).toBe("moved");
    expect(res.results[1]!.reason).toBe("not_projected");
    expect(res.counts.moved).toBe(1);
    const call = fetchMock.mock.calls[0]!;
    expect(call[0]).toBe("http://test-loomcycle:8787/v1/_ontology/placements?tenant=globex");
    expect(call[1]?.method).toBe("POST");
    expect(JSON.parse(call[1]?.body as string)).toEqual({
      scheme: "topics",
      changes: [{ document_id: "d1", add: "topics/b", remove: "topics/a" }, { document_id: "d2", add: "topics/b" }],
      dry_run: true,
    });
  });

  it("sends no dry_run and no tenant when none is given", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ ...answer, dry_run: false })]);
    await client.ontologyPlacements("topics", [{ document_id: "d1", add: "topics/b" }]);
    const call = fetchMock.mock.calls[0]!;
    expect(call[0]).toBe("http://test-loomcycle:8787/v1/_ontology/placements");
    expect(JSON.parse(call[1]?.body as string)).toEqual({ scheme: "topics", changes: [{ document_id: "d1", add: "topics/b" }] });
  });

  it.each([
    [400, "invalid_request"],
    [403, "forbidden"],
    [404, "scheme_not_found"],
    [503, "ontology_unavailable"],
  ])("throws %i %s", async (status, code) => {
    const { client } = makeClient([jsonResponse({ code, error: "refused" }, status)]);
    const err = await client.ontologyPlacements("topics", [{ document_id: "d1", add: "x" }]).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(LoomcycleError);
    expect((err as LoomcycleError).status).toBe(status);
    expect((err as LoomcycleError).code).toBe(code);
  });
});

describe("ontologySchemeTree", () => {
  const level = {
    tenant: "acme",
    scheme: { name: "topics", members: 3, unplaced: 1 },
    node: { chunk_id: "c1", tag: "topics/risk", name: "Risk", members: 3, direct_members: 1, has_children: true },
    children: [{ chunk_id: "c2", tag: "topics/risk/market", name: "Market", members: 2, direct_members: 2 }],
    documents: [{
      document_id: "d1", title: "Note", path: "/kb/n",
      placement: { status: "proposed", method: "classify", confidence: 0.75 }, also: ["topics/other"],
    }],
    next_cursor: "d1",
  };

  it("GETs the scheme with every option and returns the level typed", async () => {
    const { client, fetchMock } = makeClient([jsonResponse(level)]);
    const res = await client.ontologySchemeTree("topics", {
      node: "topics/risk", after: "d0", limit: 5, includeProposed: true, tenant: "globex",
    });
    expect(res.node?.tag).toBe("topics/risk");
    expect(res.children[0]!.direct_members).toBe(2);
    expect(res.documents[0]!.placement?.confidence).toBe(0.75);
    expect(res.next_cursor).toBe("d1");
    const call = fetchMock.mock.calls[0]!;
    expect(call[0]).toBe(
      "http://test-loomcycle:8787/v1/_ontology/schemes/tree?scheme=topics&node=topics%2Frisk&after=d0&limit=5&include_proposed=true&tenant=globex",
    );
    expect(call[1]?.method ?? "GET").toBe("GET");
  });

  it("sends only the scheme when nothing else is given", async () => {
    const { client, fetchMock } = makeClient([jsonResponse({ ...level, node: undefined })]);
    await client.ontologySchemeTree("topics");
    expect(fetchMock.mock.calls[0]![0]).toBe("http://test-loomcycle:8787/v1/_ontology/schemes/tree?scheme=topics");
  });

  it.each([
    [400, "invalid_limit"],
    [403, "forbidden"],
    [404, "scheme_not_found"],
    [404, "node_not_found"],
    [503, "ontology_unavailable"],
  ])("throws %i %s", async (status, code) => {
    const { client } = makeClient([jsonResponse({ code, error: "refused" }, status)]);
    const err = await client.ontologySchemeTree("topics").catch((e: unknown) => e);
    expect(err).toBeInstanceOf(LoomcycleError);
    expect((err as LoomcycleError).status).toBe(status);
    expect((err as LoomcycleError).code).toBe(code);
  });
});
