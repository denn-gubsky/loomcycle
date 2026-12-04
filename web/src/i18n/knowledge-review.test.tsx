// @vitest-environment happy-dom
import { act, type ReactNode } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter, Outlet, Route, Routes } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { LoomcycleI18nProvider, pseudoBundle, PSEUDO_LOCALE, type CatalogBundle } from "@loomcycle/i18n";
import { findUntranslatedText } from "@loomcycle/i18n/testing";
import { NAMESPACE, en } from "./en";
import uk from "./locales/uk";
import ReviewView from "../pages/ReviewView";
import type { Principal, ReviewStatement } from "../api";

// The review pages (RFC HQ P8c) in the pseudo-locale: every catalog string comes
// out accented, so a plain English word left on the page is a literal nobody
// extracted.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let root: Root | undefined;
let host: HTMLElement | undefined;
afterEach(() => {
  act(() => root?.unmount());
  host?.remove();
  root = undefined;
  host = undefined;
  vi.unstubAllGlobals();
  localStorage.clear();
});

async function settle() {
  for (let i = 0; i < 8; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
}

const operator = { tenant_id: "t", subject: "ops", scopes: ["substrate:tenant"], is_admin: false, legacy: false } as Principal;

const row = (over: Partial<ReviewStatement> = {}): ReviewStatement => ({
  id: "s1",
  from_id: "c1",
  to_id: "c2",
  kind: "cites",
  method: "rule:citation",
  actor: "kb/linker",
  confidence: 0.97,
  status: "proposed",
  from_title: "Article 12",
  to_title: "Law 2297-VI",
  from_document_id: "d1",
  to_document_id: "d2",
  evidence: [
    { id: "e1", quote: "as provided by Law 2297-VI" },
    { id: "e2", quote: "Quarterly field report", part: "title", stale: true },
  ],
  evidence_count: 4,
  attributes: { judge: { verdict: "accept", confidence: 0.91, rationale: "the article cites it", audited: "pending" } },
  ...over,
});

const counts = (kind: string, over = {}) => ({ kind, accepted: 0, sampled: 0, pending: 0, confirmed: 0, overturned: 0, ...over });

// A server answering the review routes with a populated queue: a judged group, a
// page of proposals, the judge's agreement report and earlier rulings.
function stubServer() {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      const json = (v: unknown) => new Response(JSON.stringify(v), { status: 200 });
      if (url.startsWith("/v1/_statements/review")) {
        if (url.includes("summarize=true")) {
          return json({
            summary: [
              { kind: "cites", method: "rule:citation", from_path_prefix: "/board", judge_verdict: "accept", count: 3, filter: { kind_exact: "cites" } },
              { kind: "", method: "", from_path_prefix: "", judge_verdict: "", count: 1 },
            ],
            total: 4,
            statements: [],
          });
        }
        return json({ statements: [row(), row({ id: "s2", from_title: "Article 13", attributes: {} })], next_cursor: "n1" });
      }
      if (url.startsWith("/v1/_statements/rulings")) {
        return json({
          rulings: [
            {
              id: "r1", action: "accept", ruled_by: "operator:ada", actor: "ada", reason: "citations hold",
              selector: { ids_count: 2 }, matched: 2, ruled: 2, failed: 1, skipped: 0,
              created_at: 1793145600000000000, reverted: false,
            },
            {
              id: "r2", action: "reject", ruled_by: "operator:ada", actor: "ada", reason: "",
              selector: {}, matched: 1, ruled: 1, failed: 0, skipped: 0,
              created_at: 1793145600000000000, reverted: true, reverted_at: 1793145700000000000, reverted_by: "v1",
            },
          ],
          next_cursor: "c2",
        });
      }
      if (url.startsWith("/v1/_statements/agreement")) {
        return json({
          tenant: "t",
          scope: "tenant",
          kinds: [counts("cites", { accepted: 12, sampled: 4, pending: 1, confirmed: 2, overturned: 1, agreement: 2 / 3 })],
          total: counts("", { accepted: 12, sampled: 4, pending: 1, confirmed: 2, overturned: 1, agreement: 2 / 3 }),
        });
      }
      return json({});
    }),
  );
}

async function mount(entry: string, catalogs: CatalogBundle[], locale: string): Promise<HTMLElement> {
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  const tree: ReactNode = (
    <LoomcycleI18nProvider locale={locale} catalogs={catalogs}>
      <MemoryRouter initialEntries={[entry]}>
        <Routes>
          <Route element={<Outlet context={{ principal: operator, userId: "", focusTenant: "" }} />}>
            <Route path="/review" element={<ReviewView />} />
          </Route>
        </Routes>
      </MemoryRouter>
    </LoomcycleI18nProvider>
  );
  await act(async () => root!.render(tree));
  await settle();
  return host;
}

const pseudo = (entry: string) => mount(entry, [pseudoBundle(NAMESPACE, en)], PSEUDO_LOCALE);

const click = async (n: Element | null | undefined) => {
  if (!n) throw new Error("nothing to click");
  await act(async () => (n as HTMLElement).click());
  await settle();
};

// What may stay English on the review page: data the stub sent (titles, kinds,
// methods, actors, paths, quotes, the reason, the rulings' selector), the
// keyboard keys, filter placeholders that are example values, and the shared
// console parts (the breadcrumb, the tree caret, the pane rail), which belong to
// the shell's area, not this one.
// Longer entries come first: each is cut out of the text in turn. "pending" is a
// filter chip's value, the wire value the URL carries.
const ALLOW = [
  "as provided by Law 2297-VI",
  "Article 12",
  "Article 13",
  "Law 2297-VI",
  "pending",
  "Quarterly field report",
  "the article cites it",
  "rule:citation",
  "rule:",
  "kb/linker",
  "cites",
  "citations hold",
  "/board",
  "ada",
  "accept",
  "2026-10-01T00:00:00Z",
  "Breadcrumb",
  "Collapse the",
  "Show the",
  "collapse",
  "expand",
];

describe("the review pages in the pseudo-locale", () => {
  it("TestKnowledgeReview_GroupsViewOverviewHasNoUntranslatedText", async () => {
    stubServer();
    const el = await pseudo("/review?scope=user");
    // Open the filters and the first group, so the form and the group's rows render.
    await click(el.querySelector('[aria-controls="review-filter-form"]'));
    await click(el.querySelector(".review-group-row .etree-caret"));
    expect(el.querySelector(".review-agreement")).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
  });

  it("TestKnowledgeReview_ProposalGroupAndDialogHaveNoUntranslatedText", async () => {
    stubServer();
    const el = await pseudo("/review?view=list&kind=cites&judge_audit=pending&status=asserted");
    // A proposal's detail.
    await click(el.querySelector(".review-row .etree-row"));
    expect(el.querySelector(".review-evidence")).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    // The checked proposals' detail.
    await click(el.querySelector('.review-row input[type="checkbox"]'));
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    // The reject-all dialog, asking its reason.
    const rejectAll = el.querySelector(".review-result button.danger");
    await click(rejectAll);
    expect(el.querySelector(".review-modal")).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
  });

  it("TestKnowledgeReview_GroupDetailHasNoUntranslatedText", async () => {
    stubServer();
    const el = await pseudo("/review");
    await click(el.querySelector(".review-group-row .etree-row"));
    expect(el.querySelector(".console-detail-actions")).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
  });
});

describe("the review pages in Ukrainian", () => {
  it("TestKnowledgeReview_UkrainianBundleTranslatesThePage", async () => {
    stubServer();
    const el = await mount("/review", [uk], "uk");
    expect(el.textContent).toContain("запропоновані твердження, що чекають на рішення");
    expect(el.textContent).toContain("Останні рішення");
  });
});
