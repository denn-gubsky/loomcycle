// @vitest-environment happy-dom
import { act, createElement, type ReactElement } from "react";
import { type Root, createRoot } from "react-dom/client";
import { renderToStaticMarkup } from "react-dom/server";
import { MemoryRouter, Outlet, Route, Routes } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  getJudgeAgreement,
  listReviewQueue,
  listRulings,
  revertRuling,
  ruleStatements,
  type Principal,
  type RulingRecord,
  type ReviewStatement,
  type RuleStatementsResponse,
} from "../api";
import { ApiError } from "../lib/apiError";
import { groupsFromSummary } from "../lib/review";
import {
  JudgeAgreement,
  noReviewRights,
  ReviewNoRights,
  RecentRulings,
  RuleConfirm,
  UndoToast,
} from "./review/parts";
import ReviewTree, { type ReviewTreeProps } from "./review/ReviewTree";
import { GroupDetail, ProposalDetail } from "./review/details";
import { activeFilters, withoutFilter } from "./review/Filters";
import ReviewView from "./ReviewView";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

afterEach(() => vi.unstubAllGlobals());

const html = (el: ReactElement) => renderToStaticMarkup(createElement(MemoryRouter, null, el));

const row = (over: Partial<ReviewStatement> = {}): ReviewStatement => ({
  id: "s1",
  from_id: "c1",
  to_id: "c2",
  kind: "cites",
  method: "rule:citation",
  actor: "kb/linker",
  confidence: 0.97,
  from_title: "Article 12",
  to_title: "Law 2297-VI",
  from_document_id: "d1",
  to_document_id: "d2",
  evidence: [{ id: "e1", quote: "as provided by Law 2297-VI " + "x".repeat(200) }],
  evidence_count: 3,
  ...over,
});

const none = new Set<string>();
const detail = (s: ReviewStatement, scope: "tenant" | "user" = "tenant") =>
  html(createElement(ProposalDetail, { s, scope, onAccept: () => {}, onReject: () => {}, onEvidence: () => {} }));

const treeProps = (over: Partial<ReviewTreeProps> = {}): ReviewTreeProps => ({
  view: "list",
  groups: [],
  open: none,
  groupRows: {},
  listRows: { rows: [], loading: false },
  quick: "",
  checked: none,
  onToggleGroup: () => {},
  onSelectGroup: () => {},
  onMoreGroup: () => {},
  onMoreList: () => {},
  onFocus: () => {},
  onToggleCheck: () => {},
  ...over,
});

describe("the review rights refusal", () => {
  it("reads a 403 from the review routes as no review rights", () => {
    expect(noReviewRights(new ApiError("403 Forbidden: ruling needs review", 403, "forbidden"))).toBe(true);
    expect(noReviewRights(new ApiError("403 Forbidden: scope", 403, "insufficient_scope"))).toBe(true);
    expect(noReviewRights(new ApiError("409 Conflict: queue changed", 409, "queue_changed"))).toBe(false);
    expect(noReviewRights(new Error("network"))).toBe(false);
  });

  it("says plainly that the viewer has no review rights and what grants them", () => {
    const out = html(createElement(ReviewNoRights, { message: "403 Forbidden: reviewing the tenant's statements is for an operator" }));
    expect(out).toContain("No review rights here");
    expect(out).toContain("<code>review</code>");
    expect(out).toContain("reviewing the tenant&#x27;s statements is for an operator");
    expect(out).not.toContain("403 Forbidden");
  });
});

describe("a proposal's detail", () => {
  it("shows from, kind, to, method and actor, confidence and the evidence in full", () => {
    const out = detail(row());
    for (const want of ["Article 12", "<code>cites</code>", "Law 2297-VI", "rule:citation", "kb/linker", "0.97", "+2 more"]) {
      expect(out).toContain(want);
    }
    expect(out).toContain('href="/documents/d1?scope=tenant"');
    expect(out).toContain(`“as provided by Law 2297-VI ${"x".repeat(200)}”`);
  });

  it("labels a quote of a chunk's title, and only that one", () => {
    const out = detail(
      row({
        evidence: [
          { id: "e1", quote: "Quarterly field report", part: "title" },
          { id: "e2", quote: "the survey found" },
        ],
        evidence_count: 2,
      }),
    );
    expect(out).toContain("“Quarterly field report”<span class=\"review-part\"> (title)</span>");
    expect(out).toContain("“the survey found”</li>");
  });

  it("shows a judge's verdict, score and rationale", () => {
    const out = detail(row({ attributes: { judge: { verdict: "reject", confidence: 0.91, rationale: "an amending act, not the law" } } }), "user");
    expect(out).toContain('class="review-judge reject"');
    expect(out).toContain("0.91");
    expect(out).toContain("an amending act, not the law");
    expect(out).toContain('href="/documents/d2?scope=user"');
  });

  it("offers Confirm and Overturn on a judge's acceptance awaiting audit, Accept and Reject otherwise", () => {
    const pending = detail(row({ status: "asserted", attributes: { judge: { verdict: "accept", confidence: 0.95, audited: "pending" } } }));
    expect(pending).toContain('class="review-audit pending"');
    expect(pending).toContain(">Confirm<");
    expect(pending).toContain(">Overturn…<");
    const settled = detail(row({ status: "asserted", attributes: { judge: { verdict: "accept", audited: "confirmed" } } }));
    expect(settled).toContain(">confirmed<");
    expect(settled).not.toContain(">Confirm<");
    const plain = detail(row());
    expect(plain).toContain(">Accept<");
    expect(plain).toContain(">Reject…<");
    expect(plain).not.toContain("review-audit");
  });
});

describe("the queue rows", () => {
  it("draws a proposal as one line — from → kind → to — with its confidence, and no ruling", () => {
    const out = html(createElement(ReviewTree, treeProps({ listRows: { rows: [row()], loading: false } })));
    expect(out).toContain("Article 12");
    expect(out).toContain("<code>cites</code>");
    expect(out).toContain('aria-label="confidence 0.97"');
    expect(out).toContain('title="Article 12 → cites → Law 2297-VI"');
    for (const ruling of [">Accept", ">Reject", ">Confirm<", ">Overturn"]) expect(out).not.toContain(ruling);
  });

  it("marks the focused and the checked rows", () => {
    const out = html(
      createElement(
        ReviewTree,
        treeProps({ listRows: { rows: [row(), row({ id: "s2" })], loading: false }, focusId: "s2", checked: new Set(["s1"]) }),
      ),
    );
    expect(out).toContain('class="etree-node review-row checked"');
    expect(out).toContain('class="etree-node review-row focused"');
  });

  it("says when the queue is empty", () => {
    expect(html(createElement(ReviewTree, treeProps()))).toContain("No proposals here.");
    expect(html(createElement(ReviewTree, treeProps({ view: "groups" })))).toContain("Nothing waiting for review.");
  });
});

describe("the groups", () => {
  const summary = [
    {
      kind: "cites", method: "rule:citation", from_path_prefix: "/board/regulatory-external", judge_verdict: "", count: 1118,
      filter: { kind_exact: "cites", method_exact: "rule:citation", from_path_prefix: "/board/regulatory-external", has_judge_verdict: false },
    },
    // An older server's group, sent without its filter.
    { kind: "subject", method: "classify", from_path_prefix: "", judge_verdict: "", count: 239 },
  ];

  it("lists the summary's groups folded, with their counts and no ruling on a row", () => {
    const groups = groupsFromSummary(summary, {});
    const out = html(createElement(ReviewTree, treeProps({ view: "groups", groups })));
    expect(out).toContain("1,118");
    expect(out).toContain('aria-label="1,118 proposals"');
    expect(out).toContain("/board/regulatory-external");
    expect(out).toContain('aria-expanded="false"');
    expect(out).toContain("(not filed)");
    expect(out).not.toContain("Accept group");
  });

  it("lists an open group's rows, and says a group without a filter is ruled from the list", () => {
    const groups = groupsFromSummary(summary, {});
    const out = html(
      createElement(
        ReviewTree,
        treeProps({
          view: "groups",
          groups,
          open: new Set([groups[0].key, groups[1].key]),
          groupRows: { [groups[0].key]: { rows: [row()], loading: false, next: "cur" } },
        }),
      ),
    );
    expect(out).toContain('aria-expanded="true"');
    expect(out).toContain("Article 12");
    expect(out).toContain(">more<");
    expect(out).toContain("rule its rows from the list view");
  });

  it("offers the group's rulings in its detail, and none for a group without a filter", () => {
    const groups = groupsFromSummary(summary, {});
    const props = { busy: false, onAccept: () => {}, onReject: () => {}, onSelectShown: () => {}, onFocus: () => {} };
    const out = html(createElement(GroupDetail, { g: groups[0], rows: [row()], ...props }));
    expect(out).toContain("Accept group");
    expect(out).toContain("Reject group…");
    expect(out).toContain("select shown");
    const bare = html(createElement(GroupDetail, { g: groups[1], rows: [], ...props }));
    expect(bare).not.toContain("Accept group");
    expect(bare).toContain("Switch to the list view");
  });
});

describe("the filter chips", () => {
  it("lists each active filter, the audit filter as one", () => {
    expect(activeFilters({ kind: "cites", min_confidence: 0.9, status: "asserted", judge_audit: "pending" })).toEqual([
      { key: "kind", label: "kind", value: "cites" },
      { key: "min_confidence", label: "min confidence", value: "0.9" },
      { key: "judge_audit", label: "judge audit", value: "pending" },
    ]);
  });
  it("removes one filter, and the audit filter's status with it", () => {
    expect(withoutFilter({ kind: "cites", actor: "a" }, "kind")).toEqual({ actor: "a" });
    expect(withoutFilter({ status: "asserted", judge_audit: "pending", kind: "x" }, "judge_audit")).toEqual({ kind: "x" });
  });
});

describe("the confirm", () => {
  const dry = (over: Partial<RuleStatementsResponse> = {}): RuleStatementsResponse => ({
    tenant: "acme", scope: "tenant", action: "accept", dry_run: true,
    matched: 2500, selected: 1000, skipped: 0, to_rule: 1000, ruled: 0, failed: 0,
    breakdown: [{ kind: "cites", method: "rule:citation", count: 1000 }],
    sample: Array.from({ length: 20 }, (_, i) => row({ id: `s${i}`, from_title: `Article ${i}` })),
    ...over,
  });

  it("shows the dry run's count, how many rulings it takes, and a sample", () => {
    const out = html(createElement(RuleConfirm, { action: "accept", dry: dry(), why: "first" }));
    expect(out).toContain("Accept 2,500 statements");
    expect(out).toContain("in 3 rulings of up to 1,000 each");
    expect(out).toContain("Article 0");
    expect(out).toContain("+14 more in the sample");
    expect(out).toContain("<code>cites</code> by rule:citation: 1,000");
  });

  it("labels a sample's quote of a chunk's title", () => {
    const sample = [row({ evidence: [{ id: "e1", quote: "Quarterly field report", part: "title" }] }), row({ id: "s2" })];
    const out = html(createElement(RuleConfirm, { action: "accept", dry: dry({ sample }), why: "first" }));
    expect(out).toContain("“Quarterly field report” (title)");
    expect(out.match(/\(title\)/g)).toHaveLength(1);
  });

  it("says why it asks again, and what will be skipped", () => {
    const out = html(createElement(RuleConfirm, { action: "reject", dry: dry({ matched: 1120, skipped: 4 }), why: "queue_changed" }));
    expect(out).toContain("The queue changed since the last count");
    expect(out).toContain("Reject 1,120 statements");
    expect(out).toContain("4 of the first 1,000 are not");
  });
});

describe("the undo toast", () => {
  it("offers Undo after a ruling and reports the undo once done", () => {
    const before = html(
      createElement(UndoToast, { toast: { text: "Accepted 1,118 statements.", rulingIds: ["r1", "r2"], scope: "tenant" } }),
    );
    expect(before).toContain("Accepted 1,118 statements.");
    expect(before).toContain(">Undo<");
    const after = html(
      createElement(UndoToast, {
        toast: { text: "1,100 statements came back to review; 18 changed since and were left as ruled.", rulingIds: ["r1", "r2"], scope: "tenant", undone: true },
      }),
    );
    expect(after).toContain("18 changed since");
    expect(after).not.toContain(">Undo<");
  });
});

describe("the review calls", () => {
  const stub = (body: unknown = {}) => {
    const f = vi.fn(async (_url: string, _init?: RequestInit) => new Response(JSON.stringify(body), { status: 200 }));
    vi.stubGlobal("fetch", f);
    return f;
  };

  it("asks the queue with the filter, the summary and the tenant focus as query parameters", async () => {
    const f = stub({ statements: [] });
    await listReviewQueue({ kinds: ["cites", "repeals"], min_confidence: 0.9, has_judge_verdict: false }, { summarize: true, tenant: "globex", scope: "user" });
    const url = new URL(f.mock.calls[0][0], "http://x");
    expect(url.pathname).toBe("/v1/_statements/review");
    expect(Object.fromEntries(url.searchParams)).toEqual({
      kinds: "cites,repeals", min_confidence: "0.9", has_judge_verdict: "false", summarize: "true", scope: "user", tenant: "globex",
    });
  });

  it("posts a ruling and its undo with the tenant focus", async () => {
    const f = stub({});
    await ruleStatements({ action: "accept", filter: { kind: "cites" }, dry_run: false, expect_count: 7 }, "globex");
    expect(f.mock.calls[0][0]).toBe("/v1/_statements/rule?tenant=globex");
    expect(JSON.parse(String(f.mock.calls[0][1]?.body))).toEqual({ action: "accept", filter: { kind: "cites" }, dry_run: false, expect_count: 7 });
    await revertRuling("r1", { scope: "tenant", scopeId: "bob" });
    expect(f.mock.calls[1][0]).toBe("/v1/_statements/revert");
    // The tenant scope names no subject.
    expect(JSON.parse(String(f.mock.calls[1][1]?.body))).toEqual({ ruling_id: "r1" });
  });

  it("names another subject's user scope on the queue, a ruling, its undo and the rulings", async () => {
    const f = stub({ rulings: [] });
    await listReviewQueue({}, { scope: "user", scopeId: "bob" });
    expect(Object.fromEntries(new URL(f.mock.calls[0][0], "http://x").searchParams)).toEqual({ scope: "user", scope_id: "bob" });
    await revertRuling("r1", { scope: "user", scopeId: "bob", tenant: "globex" });
    expect(f.mock.calls[1][0]).toBe("/v1/_statements/revert?tenant=globex");
    expect(JSON.parse(String(f.mock.calls[1][1]?.body))).toEqual({ ruling_id: "r1", scope: "user", scope_id: "bob" });
    await listRulings({ limit: 10, after: "c1", scope: "user", scopeId: "bob" });
    const u = new URL(f.mock.calls[2][0], "http://x");
    expect(u.pathname).toBe("/v1/_statements/rulings");
    expect(Object.fromEntries(u.searchParams)).toEqual({ limit: "10", after: "c1", scope: "user", scope_id: "bob" });
    await listRulings({ scope: "tenant", scopeId: "bob" });
    expect(f.mock.calls[3][0]).toBe("/v1/_statements/rulings");
  });
});

describe("the judge's agreement report", () => {
  const counts = (kind: string, over = {}) => ({ kind, accepted: 0, sampled: 0, pending: 0, confirmed: 0, overturned: 0, ...over });

  it("lists each kind and the total, with the rate over the settled sample", () => {
    const out = html(
      createElement(JudgeAgreement, {
        report: {
          tenant: "acme",
          scope: "tenant",
          kinds: [counts("elaborates", { accepted: 12, sampled: 4, pending: 1, confirmed: 2, overturned: 1, agreement: 2 / 3 }), counts("repeals", { accepted: 3 })],
          total: counts("", { accepted: 15, sampled: 4, pending: 1, confirmed: 2, overturned: 1, agreement: 2 / 3 }),
        },
        onAudit: () => {},
      }),
    );
    expect(out).toContain("<code>elaborates</code>");
    expect(out).toContain("67%");
    expect(out).toContain("all kinds");
    expect(out).toContain("Audit the 1 pending");
    // No settled sample yet: no rate, not 0%.
    expect(out).toMatch(/<code>repeals<\/code><\/td><td>3<\/td><td>0<\/td><td>0<\/td><td>0<\/td><td>0<\/td><td>—<\/td>/);
  });

  it("says when the judge has accepted nothing", () => {
    const out = html(createElement(JudgeAgreement, { report: { tenant: "acme", scope: "tenant", kinds: [], total: counts("") } }));
    expect(out).toContain("accepted nothing");
    expect(out).not.toContain("<table");
  });

  it("asks GET /v1/_statements/agreement where the review acts", async () => {
    const f = vi.fn(async () => new Response(JSON.stringify({ kinds: [], total: {} }), { status: 200 }));
    vi.stubGlobal("fetch", f);
    await getJudgeAgreement({ scope: "user", scopeId: "bob", tenant: "globex" });
    const u = new URL(String((f.mock.calls[0] as unknown[])[0]), "http://x");
    expect(u.pathname).toBe("/v1/_statements/agreement");
    expect(Object.fromEntries(u.searchParams)).toEqual({ scope: "user", scope_id: "bob", tenant: "globex" });
  });
});

describe("the recent rulings", () => {
  const rec = (over: Partial<RulingRecord> = {}): RulingRecord => ({
    id: "r1", action: "accept", ruled_by: "operator:ada", actor: "ada", reason: "citations hold",
    selector: { filter: { kind_exact: "cites" } }, matched: 3, ruled: 3, failed: 0, skipped: 0,
    created_at: 1793145600000000000, reverted: false, ...over,
  });

  it("lists each ruling with its selection and an Undo while it can be undone", () => {
    const out = html(createElement(RecentRulings, { rulings: [rec(), rec({ id: "r2", action: "reject", selector: { ids_count: 2 }, ruled: 2 })] }));
    expect(out).toContain("Recent rulings");
    expect(out).toContain("kind_exact=cites");
    expect(out).toContain("2 picked by hand");
    expect(out).toContain("citations hold");
    expect(out.match(/>Undo</g)).toHaveLength(2);
  });

  it("shows an undone ruling as undone and a revert without an Undo", () => {
    const out = html(
      createElement(RecentRulings, {
        rulings: [
          rec({ id: "v1", action: "revert", selector: { reverts: "r1aaaaaaaa" }, ruled: 3, failed: 1 }),
          rec({ reverted: true, reverted_at: 1793145700000000000, reverted_by: "v1" }),
        ],
      }),
    );
    expect(out).not.toContain(">Undo<");
    expect(out).toContain("undid r1aaaaaa");
    expect(out).toContain("1 changed");
    expect(out).toContain("undone 2026-");
    expect(out).toContain('class="review-ruling accept reverted"');
  });
});

// ---- the page, mounted against a stubbed review API ---------------------------

describe("the Review page", () => {
  type Call = { url: string; body?: Record<string, unknown> };
  let mounted: { root: Root; el: HTMLElement } | null = null;
  afterEach(() => {
    if (mounted) act(() => mounted!.root.unmount());
    mounted?.el.remove();
    mounted = null;
  });

  const operator = { tenant_id: "t", subject: "ops", scopes: ["substrate:tenant"], is_admin: false, legacy: false } as Principal;
  const rows = [row(), row({ id: "s2", from_title: "Article 13" }), row({ id: "s3", from_title: "Article 14" })];
  const groupSummary = [
    { kind: "cites", method: "rule:citation", from_path_prefix: "/board", judge_verdict: "", count: 3, filter: { kind_exact: "cites" } },
  ];

  // stub answers the queue (summary and pages), the rule route (a dry run counts 3,
  // a ruling rules what it names) and the rest empty.
  function stub(calls: Call[], opts: { empty?: boolean } = {}) {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        const body = init?.body ? (JSON.parse(String(init.body)) as Record<string, unknown>) : undefined;
        calls.push({ url, body });
        if (url.startsWith("/v1/_statements/review")) {
          const empty = !!opts.empty;
          if (url.includes("summarize=true")) {
            return new Response(JSON.stringify({ summary: empty ? [] : groupSummary, total: empty ? 0 : 3, statements: [] }), { status: 200 });
          }
          return new Response(JSON.stringify({ statements: empty ? [] : rows }), { status: 200 });
        }
        if (url.startsWith("/v1/_statements/rule")) {
          const ids = (body?.ids as string[] | undefined) ?? [];
          const n = ids.length || 3;
          return new Response(
            JSON.stringify({
              tenant: "t", scope: "tenant", action: body?.action, dry_run: body?.dry_run,
              matched: n, selected: n, skipped: 0, to_rule: body?.dry_run ? n : 0, ruled: body?.dry_run ? 0 : n, failed: 0,
              ruling_id: body?.dry_run ? undefined : "r9", sample: [],
            }),
            { status: 200 },
          );
        }
        if (url.startsWith("/v1/_statements/rulings")) return new Response(JSON.stringify({ rulings: [] }), { status: 200 });
        if (url.startsWith("/v1/_statements/agreement")) return new Response("forbidden", { status: 403 });
        return new Response("{}", { status: 200 });
      }),
    );
  }

  async function settle() {
    for (let i = 0; i < 6; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
  }

  async function mount(entry = "/review"): Promise<HTMLElement> {
    const el = document.createElement("div");
    document.body.appendChild(el);
    const root = createRoot(el);
    await act(async () =>
      root.render(
        <MemoryRouter initialEntries={[entry]}>
          <Routes>
            <Route element={<Outlet context={{ principal: operator, userId: "", focusTenant: "" }} />}>
              <Route path="/review" element={<ReviewView />} />
            </Route>
          </Routes>
        </MemoryRouter>,
      ),
    );
    await settle();
    mounted = { root, el };
    return el;
  }

  const click = async (n: Element | null | undefined) => {
    if (!n) throw new Error("nothing to click");
    await act(async () => (n as HTMLElement).click());
    await settle();
  };
  const press = async (key: string) => {
    await act(async () => window.dispatchEvent(new KeyboardEvent("keydown", { key })));
    await settle();
  };
  const button = (scope: Element | null, label: string) =>
    Array.from(scope?.querySelectorAll("button") ?? []).find((b) => b.textContent === label);
  const header = (el: HTMLElement) => el.querySelector(".console-detail-actions");
  const crumbs = (el: HTMLElement) => Array.from(el.querySelectorAll(".console-crumbs li")).map((li) => li.textContent);
  const proposalRow = (el: HTMLElement, title: string) =>
    Array.from(el.querySelectorAll<HTMLElement>(".review-row")).find((r) => r.textContent?.includes(title));
  const rule = (calls: Call[]) => calls.filter((c) => c.url.startsWith("/v1/_statements/rule")).map((c) => c.body);

  it("reads well with nothing to review", async () => {
    stub([], { empty: true });
    const el = await mount();
    expect(el.textContent).toContain("Nothing waiting for review.");
    expect(el.textContent).toContain("0 match");
    expect(button(el, "Accept all matching")?.disabled).toBe(true);
    expect(el.textContent).toContain("Keys:");
  });

  it("puts no ruling on a row; a selected proposal's header accepts and rejects it", async () => {
    const calls: Call[] = [];
    stub(calls);
    const el = await mount("/review?view=list");
    const rowButtons = Array.from(el.querySelectorAll(".review-row button")).filter((b) => !b.classList.contains("etree-caret"));
    expect(rowButtons).toEqual([]);
    await click(proposalRow(el, "Article 12")!.querySelector(".etree-row"));
    expect(crumbs(el)).toEqual(["Article 12"]);
    await click(button(header(el), "Accept"));
    expect(rule(calls)).toEqual([
      { action: "accept", ids: ["s1"], dry_run: true },
      { action: "accept", ids: ["s1"], dry_run: false, expect_count: 1 },
    ]);

    await click(proposalRow(el, "Article 13")!.querySelector(".etree-row"));
    await click(button(header(el), "Reject…"));
    // A reject asks its reason first.
    const dialog = el.querySelector(".review-modal")!;
    expect(dialog.textContent).toContain("Reason (required)");
    const input = dialog.querySelector("input") as HTMLInputElement;
    await act(async () => {
      Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, "wrong act");
      input.dispatchEvent(new Event("input", { bubbles: true }));
    });
    await click(button(dialog, "Reject"));
    expect(rule(calls).slice(-1)[0]).toMatchObject({ action: "reject", ids: ["s2"], reason: "wrong act", dry_run: false });
  });

  it("rules a group from its detail, counting before it confirms", async () => {
    const calls: Call[] = [];
    stub(calls);
    const el = await mount();
    const group = el.querySelector(".review-group-row > .etree-row")!;
    await click(group);
    expect(button(header(el), "Accept group")).toBeDefined();
    await click(button(header(el), "Accept group"));
    await click(button(el.querySelector(".review-modal"), "Count"));
    // Counted first; nothing ruled until the count is confirmed.
    expect(rule(calls)).toEqual([{ action: "accept", filter: { kind_exact: "cites" }, dry_run: true }]);
    expect(el.querySelector(".review-confirm")?.textContent).toContain("Accept 3 statements");
    await click(button(el.querySelector(".review-modal"), "Accept 3"));
    expect(rule(calls).slice(-1)[0]).toEqual({ action: "accept", filter: { kind_exact: "cites" }, dry_run: false, expect_count: 3 });
    expect(el.querySelector(".review-toast")?.textContent).toContain("Accepted 3 statements.");
  });

  it("counts all matching before it confirms", async () => {
    const calls: Call[] = [];
    stub(calls);
    const el = await mount();
    await click(button(el, "Reject all matching…"));
    const dialog = el.querySelector(".review-modal")!;
    const input = dialog.querySelector("input") as HTMLInputElement;
    await act(async () => {
      Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, "noise");
      input.dispatchEvent(new Event("input", { bubbles: true }));
    });
    await click(button(dialog, "Count"));
    expect(rule(calls)).toEqual([{ action: "reject", filter: {}, reason: "noise", dry_run: true }]);
    await click(button(el.querySelector(".review-modal"), "Cancel"));
    expect(rule(calls)).toHaveLength(1);
  });

  it("summarises the checked proposals, apart from the focused one, and rules them", async () => {
    const calls: Call[] = [];
    stub(calls);
    const el = await mount("/review?view=list");
    await click(proposalRow(el, "Article 12")!.querySelector(".etree-row"));
    await click(proposalRow(el, "Article 13")!.querySelector("input[type=checkbox]"));
    await click(proposalRow(el, "Article 14")!.querySelector("input[type=checkbox]"));
    expect(crumbs(el)).toEqual(["2 selected"]);
    // Checking did not move the focus.
    expect(proposalRow(el, "Article 12")!.className).toContain("focused");
    await click(button(header(el), "Accept selected"));
    await click(button(el.querySelector(".review-modal"), "Count"));
    expect(rule(calls)).toEqual([{ action: "accept", ids: ["s2", "s3"], dry_run: true }]);
  });

  it("walks the rows with j/k and rules the focused one with a and r", async () => {
    const calls: Call[] = [];
    stub(calls);
    const el = await mount("/review?view=list");
    await press("j");
    expect(proposalRow(el, "Article 12")!.className).toContain("focused");
    await press("j");
    expect(crumbs(el)).toEqual(["Article 13"]);
    await press("k");
    expect(crumbs(el)).toEqual(["Article 12"]);
    await press("e");
    expect(document.activeElement?.getAttribute("aria-label")).toBe("evidence");
    await press("a");
    expect(rule(calls).slice(-1)[0]).toMatchObject({ action: "accept", ids: ["s1"], dry_run: false });
    // The next row took the focus; r asks for its reason.
    await press("r");
    expect(el.querySelector(".review-modal h3")?.textContent).toBe("Reject 1 statement");
  });

  it("unfolds the filters, and removes a filter by its chip", async () => {
    const calls: Call[] = [];
    stub(calls);
    const el = await mount("/review?kind=cites&actor=kb%2Flinker");
    expect(el.querySelector("form.review-filters")).toBeNull();
    const toggle = button(el, "filters (2)")!;
    expect(toggle.getAttribute("aria-expanded")).toBe("false");
    await click(toggle);
    expect(el.querySelector("form.review-filters")).not.toBeNull();
    await click(button(el, "filters (2)"));
    expect(el.querySelector("form.review-filters")).toBeNull();

    const before = calls.filter((c) => c.url.includes("summarize=true")).length;
    await click(el.querySelector('[aria-label="Remove the kind filter"]'));
    const summaries = calls.filter((c) => c.url.includes("summarize=true"));
    expect(summaries.length).toBe(before + 1);
    const q = new URL(summaries[summaries.length - 1].url, "http://x").searchParams;
    expect(q.get("kind")).toBeNull();
    expect(q.get("actor")).toBe("kb/linker");
    expect(button(el, "filters (1)")).toBeDefined();
  });
});
