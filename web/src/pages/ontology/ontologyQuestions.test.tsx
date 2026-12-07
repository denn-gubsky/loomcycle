// @vitest-environment happy-dom
import { act } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter, Outlet, Route, Routes } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { OntologyConcept, OntologyResponse, OntologySchemeConceptsPage, Principal } from "../../api";
import { ApiError } from "../../lib/apiError";
import { loadMoreSchemeConcepts } from "../../lib/ontologySchemePaging";
import { questionsPlanLines } from "../../lib/ontologyQuestions";
import OntologySection from "../OntologyPage";

// The ontology's competency questions on the Ontology page (RFC GQ P7.6): the
// Questions tab and its run, the plan's would_fail, the compare after a write, and
// the scheme "load more" (RFC GM P1.5, PR6) — mounted against a stubbed server.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const operator = { tenant_id: "t", subject: "ops", scopes: ["substrate:tenant"], is_admin: false, legacy: false } as Principal;
const member = { tenant_id: "t", subject: "m", scopes: [], is_admin: false, legacy: false } as Principal;

const concept = (i: number, name = `C${i}`): OntologyConcept => ({
  scheme: "Topics",
  name,
  path: [name],
  tag: `topics/${name.toLowerCase()}`,
  chunk_id: `k${i}`,
});

const base: OntologyResponse = {
  tenant: "t",
  path: "/memory/ontology",
  document_id: "doc-onto",
  status: "confirmed",
  confirmed: true,
  provisioned: true,
  content_version: "v1",
  sections: ["classes", "questions"],
  terms: [{ name: "Memo", source: "tenant" }],
  effective: [{ name: "Memo", source: "tenant" }],
  class_chunks: { Memo: "c-memo" },
};

// What an operator's read carries: the questions as declared, with the section's
// own issues. A member's read carries neither (nor the section's name).
const withQuestions: OntologyResponse = {
  ...base,
  questions: [
    {
      chunk_id: "q1",
      question: "Which memos set the lending limit?",
      groups: ["Lending"],
      sources: [{ form: "key", value: "memo:limit" }],
    },
    {
      chunk_id: "q2",
      question: "Who approves a credit line?",
      groups: ["Lending"],
      sources: [{ form: "path", value: "/policies/credit" }],
      issues: ["q2: an issue the server reported"],
    },
    { chunk_id: "q3", question: "What is the board's remit?", sources: [{ form: "work", value: "charter#remit" }] },
  ],
  question_issues: ["a section issue"],
};

const forMember: OntologyResponse = { ...base, sections: ["classes"] };

const questionsRun = {
  ran: 2,
  pass: 1,
  fail: 1,
  unresolved: 0,
  not_run: 1,
  complete: false,
  top_documents: 10,
  backend: "vector",
  unavailable: "",
  issues: [],
  questions: [
    {
      chunk_id: "q1",
      question: "Which memos set the lending limit?",
      groups: ["Lending"],
      result: "pass",
      sources: [{ form: "key", value: "memo:limit", document_id: "doc-limit", rank: 2 }],
      out_of_force: false,
      would_fail: false,
    },
    {
      chunk_id: "q2",
      question: "Who approves a credit line?",
      groups: ["Lending"],
      result: "fail",
      sources: [{ form: "path", value: "/policies/credit", document_id: "doc-credit" }],
      out_of_force: false,
      would_fail: false,
    },
    {
      chunk_id: "q3",
      question: "What is the board's remit?",
      result: "not_run",
      sources: [{ form: "work", value: "charter#remit", issue: "no document has that key" }],
      out_of_force: false,
      would_fail: false,
    },
  ],
};

type Call = { url: string; body?: Record<string, unknown> };

function stub(calls: Call[], answer: (url: string, body?: Record<string, unknown>) => Response | undefined, ontology: OntologyResponse) {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const body = init?.body ? (JSON.parse(String(init.body)) as Record<string, unknown>) : undefined;
      calls.push({ url, body });
      const a = answer(url, body);
      if (a) return a;
      if (url === "/v1/_ontology/job") return json({ tenant: "t", job: null });
      if (url.startsWith("/v1/_ontology")) return json(ontology);
      return new Response("404 page not found", { status: 404 });
    }),
  );
}
const json = (v: unknown, status = 200) => new Response(JSON.stringify(v), { status });

async function settle() {
  for (let i = 0; i < 6; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
}

let mounted: { root: Root; el: HTMLElement } | null = null;
afterEach(() => {
  if (mounted) {
    act(() => mounted!.root.unmount());
    mounted.el.remove();
  }
  mounted = null;
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

async function mount(principal: Principal, entry = "/"): Promise<HTMLElement> {
  const el = document.createElement("div");
  document.body.appendChild(el);
  const root = createRoot(el);
  await act(async () =>
    root.render(
      <MemoryRouter initialEntries={[entry]}>
        <Routes>
          <Route element={<Outlet context={{ principal, userId: "" }} />}>
            <Route path="/" element={<OntologySection />} />
          </Route>
        </Routes>
      </MemoryRouter>,
    ),
  );
  await settle();
  mounted = { root, el };
  return el;
}

const sectionNames = (el: HTMLElement) =>
  Array.from(el.querySelectorAll('.onto-section > .etree-row > .etree-name')).map((n) => n.textContent);
const buttonByText = (scope: Element, label: string) =>
  Array.from(scope.querySelectorAll("button")).find((b) => b.textContent === label);
async function click(b: Element | undefined | null) {
  await act(async () => (b as HTMLElement).click());
  await settle();
}

describe("the Questions tab", () => {
  it("TestOntologyQuestions_OperatorSeesDeclaredQuestionsByGroup", async () => {
    stub([], () => undefined, withQuestions);
    const el = await mount(operator, "/?section=questions");
    expect(sectionNames(el)).toContain("questions");
    const detail = el.querySelector(".console-detail")!;
    const groups = Array.from(detail.querySelectorAll(".ontology-question-group > .console-section-label")).map(
      (g) => g.textContent,
    );
    expect(groups).toEqual(["Lending", "Not under a group"]);
    expect(detail.textContent).toContain("Which memos set the lending limit?");
    expect(detail.textContent).toContain("/policies/credit");
    expect(detail.textContent).toContain("q2: an issue the server reported");
    expect(detail.textContent).toContain("a section issue");
  });

  it("TestOntologyQuestions_MemberGetsNoQuestionsTab", async () => {
    stub([], () => undefined, forMember);
    const el = await mount(member, "/?section=questions");
    expect(sectionNames(el)).not.toContain("questions");
    expect(el.querySelector(".ontology-question")).toBeNull();
    expect(buttonByText(el, "Run now")).toBeUndefined();
  });

  it("TestOntologyQuestions_RunNowPlansNoChangesAndShowsEachResult", async () => {
    const calls: Call[] = [];
    stub(
      calls,
      (url) =>
        url === "/v1/_ontology/plan"
          ? json({ tenant: "t", fingerprint: "fp", complete: true, changes: [], questions: questionsRun })
          : undefined,
      withQuestions,
    );
    const el = await mount(operator, "/?section=questions");
    await click(buttonByText(el, "Run now"));
    expect(calls.filter((c) => c.url === "/v1/_ontology/plan").map((c) => c.body)).toEqual([
      { changes: [], run_questions: true },
    ]);
    const results = Array.from(el.querySelectorAll(".ontology-question [data-result]")).map((m) => m.getAttribute("data-result"));
    expect(results).toEqual(["pass", "fail", "not_run"]);
    const detail = el.querySelector(".console-detail")!;
    expect(detail.textContent).toContain("result 2");
    expect(detail.textContent).toContain("not among the results");
    expect(detail.textContent).toContain("not resolved: no document has that key");
    // incomplete is said, not hidden
    expect(detail.textContent).toContain("Not every question was run");
    // a source's document is its id, linked to the tenant-scope document
    const link = detail.querySelector('a[href="/documents/doc-limit?scope=tenant"]');
    expect(link?.textContent).toBe("doc-limit");
  });

  it("TestOntologyQuestions_RunUnavailableIsShown", async () => {
    stub(
      [],
      (url) =>
        url === "/v1/_ontology/plan"
          ? json({
              tenant: "t",
              fingerprint: "fp",
              complete: true,
              changes: [],
              questions: { ...questionsRun, ran: 0, pass: 0, fail: 0, not_run: 3, unavailable: "no embedder is configured", questions: [] },
            })
          : undefined,
      withQuestions,
    );
    const el = await mount(operator, "/?section=questions");
    await click(buttonByText(el, "Run now"));
    expect(el.querySelector(".console-detail")!.textContent).toContain("The questions could not be run: no embedder is configured");
  });
});

describe("the plan shows the questions a change would fail", () => {
  const releases = [
    { seq: 3, content_version: "c3", fingerprint: "f3", reason: "apply", created_at: 1764000000000000000, entries: 12 },
    { seq: 2, content_version: "c2", fingerprint: "f2", reason: "confirm", created_at: 1763990000000000000, entries: 11 },
  ];
  const planned = {
    ...questionsRun,
    complete: true,
    not_run: 0,
    note: "a retired entry's documents stay searchable",
    questions: [
      { ...questionsRun.questions[0], out_of_force: true, would_fail: true },
      { ...questionsRun.questions[1], out_of_force: true, would_fail: false },
      { ...questionsRun.questions[2], result: "unresolved" },
    ],
  };
  const plan = {
    tenant: "t",
    fingerprint: "fp1",
    complete: true,
    changes: [{ op: "retire", entry: { chunk_id: "c-memo", name: "Memo", section: "classes", kind: "class" }, risk: "stales", counts: {}, release: 2 }],
    questions: planned,
  };

  it("TestOntologyQuestions_RollbackPlanAsksRunQuestionsAndHighlightsWouldFail", async () => {
    const calls: Call[] = [];
    stub(
      calls,
      (url) => {
        if (url === "/v1/_ontology/releases") return json({ tenant: "t", releases });
        if (url === "/v1/_ontology/plan") return json(plan);
        if (url === "/v1/_ontology/rollback")
          return json({
            tenant: "t",
            rollback: { release: 2, release_content_version: "c2", content_version: "c2", matches: true, risk: "stales", applied: [] },
            questions_run: {
              before: questionsRun,
              after: { ...questionsRun, pass: 0 },
              stopped_passing: [{ chunk_id: "q1", question: "Which memos set the lending limit?", result: "fail" }],
            },
          });
        return undefined;
      },
      withQuestions,
    );
    const el = await mount(operator, "/?section=releases");
    const row = Array.from(el.querySelectorAll("table.ontology-releases tbody tr")).find(
      (r) => r.querySelector("td")?.textContent === "2",
    )!;
    await click(buttonByText(row, "roll back to this release"));
    expect(calls.find((c) => c.url === "/v1/_ontology/plan")?.body).toEqual({
      changes: [{ op: "release", seq: 2 }],
      run_questions: true,
    });
    const view = el.querySelector("[aria-label='competency questions in the plan']")!;
    expect(view).not.toBeNull();
    const failing = Array.from(view.querySelectorAll("[data-would-fail='true']")).map((li) => li.textContent);
    expect(failing).toHaveLength(1);
    expect(failing[0]).toContain("Which memos set the lending limit?");
    expect(failing[0]).toContain("would stop passing");
    expect(view.textContent).toContain("Who approves a credit line?");
    expect(view.textContent).toContain("out of force");
    // the question nothing rests on is not listed
    expect(view.textContent).not.toContain("board's remit");
    expect(view.querySelector("[role=alert]")?.textContent).toContain("1 question that passes now would stop passing");

    await click(buttonByText(el.querySelector("[aria-label='rollback plan']")!, "Apply rollback to release 2"));
    expect(calls.find((c) => c.url === "/v1/_ontology/rollback")?.body).toEqual({
      seq: 2,
      plan_fingerprint: "fp1",
      run_questions: true,
    });
    const compare = el.querySelector("[aria-label='competency questions before and after']")!;
    expect(compare.textContent).toContain("1 question stopped passing");
    expect(compare.textContent).toContain("Which memos set the lending limit?");
    expect(compare.textContent).toContain("Passing before: 1; after: 0.");
  });

  it("TestOntologyQuestions_RollbackWithoutQuestionsAsksNoRun", async () => {
    const calls: Call[] = [];
    stub(
      calls,
      (url) => {
        if (url === "/v1/_ontology/releases") return json({ tenant: "t", releases });
        if (url === "/v1/_ontology/plan") return json({ ...plan, questions: undefined });
        return undefined;
      },
      base,
    );
    const el = await mount(operator, "/?section=releases");
    const row = Array.from(el.querySelectorAll("table.ontology-releases tbody tr")).find(
      (r) => r.querySelector("td")?.textContent === "2",
    )!;
    await click(buttonByText(row, "roll back to this release"));
    expect(calls.find((c) => c.url === "/v1/_ontology/plan")?.body).toEqual({ changes: [{ op: "release", seq: 2 }] });
  });

  it("TestOntologyQuestions_AcceptChangeConfirmsWouldFailAndShowsWhatStoppedPassing", async () => {
    const calls: Call[] = [];
    const proposed: OntologyResponse = {
      ...withQuestions,
      proposals: [
        {
          chunk_id: "p-retire",
          name: "retire: Memo",
          status: "proposed",
          change: { op: "retire", target: "c-memo", target_name: "Memo", section: "classes", kind: "class" },
        },
      ],
    };
    stub(
      calls,
      (url) => {
        if (url === "/v1/_ontology/plan") return json(plan);
        if (url === "/v1/_ontology/proposals")
          return json({
            ...withQuestions,
            questions_run: {
              before: questionsRun,
              stopped_passing: [{ chunk_id: "q1", question: "Which memos set the lending limit?", result: "fail" }],
              unavailable: "the search timed out",
            },
          });
        return undefined;
      },
      proposed,
    );
    const confirm = vi.fn((_text: string) => true);
    vi.stubGlobal("confirm", confirm);
    const el = await mount(operator, "/?section=suggestions");
    const row = Array.from(el.querySelectorAll<HTMLElement>('[role="treeitem"] .etree-row')).find(
      (r) => r.querySelector(".etree-name")?.textContent === "retire: Memo",
    )!;
    await click(row);
    await click(buttonByText(el.querySelector(".console-detail")!, "accept"));
    expect(calls.find((c) => c.url === "/v1/_ontology/plan")?.body).toEqual({
      changes: [{ op: "proposal", id: "p-retire" }],
      run_questions: true,
    });
    expect(confirm.mock.calls[0][0]).toContain("Would stop passing: Which memos set the lending limit?");
    expect(calls.find((c) => c.url === "/v1/_ontology/proposals")?.body).toEqual({
      chunk_id: "p-retire",
      action: "accept",
      plan_fingerprint: "fp1",
      run_questions: true,
    });
    const compare = el.querySelector("[aria-label='competency questions before and after']")!;
    expect(compare.textContent).toContain("1 question stopped passing");
    // the run after failed: said, and the count before alone is shown
    expect(compare.textContent).toContain("The run after the write failed (the search timed out); the write stands.");
    expect(compare.textContent).toContain("Passing before: 1.");
  });

  it("TestOntologyQuestions_ConfirmTextNamesEachQuestionThatWouldFail", () => {
    const lines = questionsPlanLines(planned as never);
    expect(lines).toEqual([
      "2 competency questions rest on this change.",
      "Would stop passing: Which memos set the lending limit?",
    ]);
    expect(questionsPlanLines(undefined)).toEqual([]);
  });
});

describe("a cut scheme reads on with load more", () => {
  const first = Array.from({ length: 3 }, (_, i) => concept(i));
  const cut: OntologyResponse = {
    ...base,
    sections: ["classes", "schemes"],
    schemes: [{ name: "Topics", chunk_id: "s-topics", concepts: first, concepts_total: 5, concepts_next: "k2" }],
  };

  async function openScheme(el: HTMLElement) {
    const row = Array.from(el.querySelectorAll<HTMLElement>('[role="treeitem"] .etree-row')).find(
      (r) => r.querySelector(".etree-name")?.textContent === "Topics",
    )!;
    await click(row);
  }
  const conceptNames = (el: HTMLElement) =>
    Array.from(el.querySelectorAll('[role="group"] [role="group"] .etree-name, [role="group"] .etree-name'))
      .map((n) => n.textContent)
      .filter((n) => /^C\d$/.test(n ?? ""));

  it("TestOntologyQuestions_LoadMoreAppendsTheNextPage", async () => {
    const calls: Call[] = [];
    stub(
      calls,
      (url) =>
        url.startsWith("/v1/_ontology/schemes/concepts")
          ? json({ scheme: "Topics", document_id: "doc-onto", content_version: "v1", total: 5, concepts: [concept(3), concept(4)] })
          : undefined,
      cut,
    );
    const el = await mount(operator, "/?section=schemes");
    await openScheme(el);
    expect(el.querySelector(".console-detail")!.textContent).toContain("3 of 5 shown");
    await click(buttonByText(el, "Load more concepts"));
    const pages = calls.filter((c) => c.url.startsWith("/v1/_ontology/schemes/concepts"));
    expect(pages.map((c) => c.url)).toEqual(["/v1/_ontology/schemes/concepts?scheme=Topics&after=k2"]);
    expect(new Set(conceptNames(el))).toEqual(new Set(["C0", "C1", "C2", "C3", "C4"]));
    // the last page: no more to load
    expect(buttonByText(el, "Load more concepts")).toBeUndefined();
  });

  it("TestOntologyQuestions_StaleCursorReloadsTheSchemeFromTheTop", async () => {
    const calls: Call[] = [];
    stub(
      calls,
      (url) => {
        if (!url.startsWith("/v1/_ontology/schemes/concepts")) return undefined;
        if (url.includes("after=")) return json({ code: "cursor_stale", error: "after names no concept of that scheme" }, 409);
        return json({ scheme: "Topics", document_id: "doc-onto", content_version: "v2", total: 2, concepts: [concept(7), concept(8)] });
      },
      cut,
    );
    const el = await mount(operator, "/?section=schemes");
    await openScheme(el);
    await click(buttonByText(el, "Load more concepts"));
    const pages = calls.filter((c) => c.url.startsWith("/v1/_ontology/schemes/concepts")).map((c) => c.url);
    expect(pages).toEqual([
      "/v1/_ontology/schemes/concepts?scheme=Topics&after=k2",
      "/v1/_ontology/schemes/concepts?scheme=Topics",
    ]);
    // replaced, not appended
    expect(new Set(conceptNames(el))).toEqual(new Set(["C7", "C8"]));
    expect(el.querySelector(".console-detail")!.textContent).toContain("read again from its first concept");
  });
});

describe("loadMoreSchemeConcepts", () => {
  const scheme = { name: "Topics", concepts: [concept(0)], concepts_total: 3, concepts_next: "k0" };
  const page = (cv: string | undefined, cs: OntologyConcept[], next?: string): OntologySchemeConceptsPage => ({
    scheme: "Topics",
    document_id: "d",
    content_version: cv,
    total: 3,
    concepts: cs,
    next,
  });

  it("TestSchemePaging_AChangedContentVersionReadsFromTheTop", async () => {
    const asked: (string | undefined)[] = [];
    const res = await loadMoreSchemeConcepts(scheme, "v1", async (_n, after) => {
      asked.push(after);
      return after ? page("v2", [concept(1)], "k1") : page("v2", [concept(5), concept(6)], "k6");
    });
    expect(asked).toEqual(["k0", undefined]);
    expect(res.reloaded).toBe(true);
    expect(res.version).toBe("v2");
    expect(res.scheme.concepts?.map((c) => c.name)).toEqual(["C5", "C6"]);
    expect(res.scheme.concepts_next).toBe("k6");
  });

  it("TestSchemePaging_AMissingContentVersionIsNotCompared", async () => {
    const res = await loadMoreSchemeConcepts(scheme, "v1", async () => page(undefined, [concept(1)], "k1"));
    expect(res.reloaded).toBe(false);
    expect(res.version).toBe("v1");
    expect(res.scheme.concepts?.map((c) => c.name)).toEqual(["C0", "C1"]);
    const unknown = await loadMoreSchemeConcepts(scheme, undefined, async () => page("v9", [concept(1)]));
    expect(unknown.reloaded).toBe(false);
    expect(unknown.scheme.concepts_next).toBeUndefined();
  });

  it("TestSchemePaging_OtherRefusalsAreThrown", async () => {
    await expect(
      loadMoreSchemeConcepts(scheme, "v1", async () => {
        throw new ApiError("404 Not Found", 404, "scheme_not_found");
      }),
    ).rejects.toThrow("404");
  });
});
