// @vitest-environment happy-dom
import { act, type ReactNode } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter, Outlet, Route, Routes } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { LoomcycleI18nProvider, pseudoBundle, PSEUDO_LOCALE } from "@loomcycle/i18n";
import { findUntranslatedText } from "@loomcycle/i18n/testing";
import { NAMESPACE, en } from "../../i18n/en";
import type { OntologyResponse, Principal } from "../../api";
import OntologySection from "../OntologyPage";

// Moving a scheme's concepts into a scheme document, or back inline, from the scheme's
// detail (RFC GM P1.5 PR7): an operator's button labelled by the direction, planned
// first ({op: move_scheme}), confirmed against the plan, sent with its fingerprint; a
// stale plan re-plans, a refusal reads as the server's sentence.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const operator = { tenant_id: "t", subject: "ops", scopes: ["substrate:tenant"], is_admin: false, legacy: false } as Principal;
const member = { tenant_id: "t", subject: "m", scopes: [], is_admin: false, legacy: false } as Principal;

const concept = (scheme: string, name: string, id: string) => ({ scheme, name, path: [name], tag: `${scheme}/${name}`, chunk_id: id });

const ontology: OntologyResponse = {
  tenant: "t",
  path: "/memory/ontology",
  document_id: "doc-onto",
  status: "confirmed",
  confirmed: true,
  provisioned: true,
  sections: ["classes", "schemes"],
  terms: [],
  effective: [],
  schemes: [
    { name: "Topics", chunk_id: "s-topics", concepts: [concept("Topics", "Risk", "k-risk")] },
    { name: "Grades", chunk_id: "s-grades", document: "doc-grades", concepts: [concept("Grades", "Credit", "k-credit")] },
  ],
} as OntologyResponse;

const plan = (fingerprint: string) => ({
  fingerprint,
  complete: true,
  changes: [
    {
      op: "move_scheme",
      entry: { chunk_id: "s-topics", name: "Topics", section: "schemes", kind: "scheme" },
      risk: "none",
      counts: {
        concepts: { n: 1, effect: "none", tenant_scope: 1 },
        chunks: { n: 2, effect: "none", tenant_scope: 2 },
      },
      notes: ["the 2 chunks under scheme \"Topics\" move into a new tenant document the move creates, each keeping its chunk id"],
    },
  ],
});

const moved = {
  tenant: "t",
  move: {
    scheme: { chunk_id: "s-topics", name: "Topics", section: "schemes", kind: "scheme" },
    to: "document",
    from_document: "doc-onto",
    to_document: "doc-new",
    document_created: true,
    concepts: 1,
    chunks: 2,
    content_version_before: "c1",
    content_version: "c2",
    release: 7,
    warnings: ["a warning from the server"],
  },
};

type Call = { url: string; body?: Record<string, unknown> };
const json = (v: unknown, status = 200) => new Response(JSON.stringify(v), { status });

function stub(calls: Call[], answer: (url: string, body?: Record<string, unknown>) => Response | undefined) {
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

async function mount(principal: Principal, wrap: (n: ReactNode) => ReactNode = (n) => n): Promise<HTMLElement> {
  const el = document.createElement("div");
  document.body.appendChild(el);
  const root = createRoot(el);
  await act(async () =>
    root.render(
      wrap(
        <MemoryRouter initialEntries={["/?section=schemes"]}>
          <Routes>
            <Route element={<Outlet context={{ principal, userId: "" }} />}>
              <Route path="/" element={<OntologySection />} />
            </Route>
          </Routes>
        </MemoryRouter>,
      ),
    ),
  );
  await settle();
  mounted = { root, el };
  return el;
}

async function click(b: Element | undefined | null) {
  await act(async () => (b as HTMLElement).click());
  await settle();
}
async function selectScheme(el: HTMLElement, name: string) {
  const row = Array.from(el.querySelectorAll<HTMLElement>('[role="treeitem"] > .etree-row')).find(
    (r) => r.querySelector(".etree-name")?.textContent === name,
  );
  await click(row);
}
const detail = (el: HTMLElement) => el.querySelector(".console-detail") as HTMLElement;
const buttonByText = (scope: Element, label: string) =>
  Array.from(scope.querySelectorAll("button")).find((b) => b.textContent === label);

describe("moving a scheme", () => {
  it("TestOntologySchemeMove_OperatorSeesTheDirectionOfEachScheme", async () => {
    stub([], () => undefined);
    const el = await mount(operator);
    await selectScheme(el, "Topics");
    expect(buttonByText(detail(el), "Move into a document")).toBeDefined();
    expect(buttonByText(detail(el), "Move back inline")).toBeUndefined();

    await selectScheme(el, "Grades");
    expect(buttonByText(detail(el), "Move back inline")).toBeDefined();
    expect(buttonByText(detail(el), "Move into a document")).toBeUndefined();
    // the document holding the concepts is linked at tenant scope
    expect(detail(el).querySelector('a[href="/documents/doc-grades?scope=tenant"]')?.textContent).toBe("doc-grades");
  });

  it("TestOntologySchemeMove_MemberSeesNoMoveButton", async () => {
    stub([], () => undefined);
    const el = await mount(member);
    await selectScheme(el, "Topics");
    expect(buttonByText(detail(el), "Move into a document")).toBeUndefined();
    await selectScheme(el, "Grades");
    expect(buttonByText(detail(el), "Move back inline")).toBeUndefined();
  });

  it("TestOntologySchemeMove_PlansConfirmsAndSendsTheFingerprint", async () => {
    const calls: Call[] = [];
    stub(calls, (url) => {
      if (url === "/v1/_ontology/plan") return json(plan("fp1"));
      if (url === "/v1/_ontology/schemes/move") return json(moved);
      return undefined;
    });
    const confirm = vi.fn((_text: string) => true);
    vi.stubGlobal("confirm", confirm);
    const el = await mount(operator);
    await selectScheme(el, "Topics");
    await click(buttonByText(detail(el), "Move into a document"));

    expect(calls.find((c) => c.url === "/v1/_ontology/plan")?.body).toEqual({
      changes: [{ op: "move_scheme", entry: "s-topics" }],
    });
    const text = confirm.mock.calls[0][0];
    expect(text).toContain('Move the concepts of scheme "Topics" into a new scheme document?');
    expect(text).toContain("Concepts: 1; chunks that move: 2.");
    expect(text).toContain("into a new tenant document the move creates");
    expect(calls.find((c) => c.url === "/v1/_ontology/schemes/move")?.body).toEqual({
      scheme: "s-topics",
      to: "document",
      fingerprint: "fp1",
    });
    // the ontology is read again after the move, and the result is shown on the scheme
    const moveAt = calls.findIndex((c) => c.url === "/v1/_ontology/schemes/move");
    expect(calls.slice(moveAt + 1).some((c) => c.url === "/v1/_ontology")).toBe(true);
    const status = detail(el).querySelector('[role="status"]')!;
    expect(status.textContent).toContain("Moved into the new document doc-new: concepts 1, chunks 2.");
    expect(status.textContent).toContain("Release 7 was taken");
    expect(status.textContent).toContain("Warning: a warning from the server");
  });

  it("TestOntologySchemeMove_DeclineSendsNoMove", async () => {
    const calls: Call[] = [];
    stub(calls, (url) => (url === "/v1/_ontology/plan" ? json(plan("fp1")) : undefined));
    vi.stubGlobal("confirm", vi.fn(() => false));
    const el = await mount(operator);
    await selectScheme(el, "Grades");
    await click(buttonByText(detail(el), "Move back inline"));
    expect(calls.some((c) => c.url === "/v1/_ontology/plan")).toBe(true);
    expect(calls.some((c) => c.url === "/v1/_ontology/schemes/move")).toBe(false);
  });

  it("TestOntologySchemeMove_StalePlanIsPlannedAgain", async () => {
    const calls: Call[] = [];
    let plans = 0;
    stub(calls, (url, body) => {
      if (url === "/v1/_ontology/plan") return json(plan(`fp${++plans}`));
      if (url === "/v1/_ontology/schemes/move") {
        if (body?.fingerprint === "fp1")
          return json({ code: "plan_stale", error: "the ontology changed", fingerprint: "fp2", plan: plan("fp2") }, 409);
        return json({ ...moved, move: { ...moved.move, to: "inline", from_document: "doc-grades", to_document: "doc-onto", document_created: false, release: undefined, warnings: undefined } });
      }
      return undefined;
    });
    const confirm = vi.fn((_text: string) => true);
    vi.stubGlobal("confirm", confirm);
    const el = await mount(operator);
    await selectScheme(el, "Grades");
    await click(buttonByText(detail(el), "Move back inline"));

    expect(confirm).toHaveBeenCalledTimes(2);
    expect(confirm.mock.calls[0][0]).toContain("back into the ontology document?");
    const moves = calls.filter((c) => c.url === "/v1/_ontology/schemes/move").map((c) => c.body);
    expect(moves).toEqual([
      { scheme: "s-grades", to: "inline", fingerprint: "fp1" },
      { scheme: "s-grades", to: "inline", fingerprint: "fp2" },
    ]);
    expect(el.querySelector(".settings-error")).toBeNull();
    expect(detail(el).querySelector('[role="status"]')?.textContent).toContain(
      "Moved back into the ontology document from document doc-grades",
    );
  });

  it("TestOntologySchemeMove_RefusalShowsTheServerSentenceAndNoResult", async () => {
    stub([], (url) => {
      if (url === "/v1/_ontology/plan") return json(plan("fp1"));
      if (url === "/v1/_ontology/schemes/move")
        return json(
          {
            code: "scheme_move_refused",
            error: 'move_scheme: scheme "Topics" has an open change proposal; accept or reject it first',
            move: moved.move,
          },
          409,
        );
      return undefined;
    });
    vi.stubGlobal("confirm", vi.fn(() => true));
    const el = await mount(operator);
    await selectScheme(el, "Topics");
    await click(buttonByText(detail(el), "Move into a document"));
    expect(el.querySelector(".settings-error")?.textContent).toBe(
      'The scheme was not moved: move_scheme: scheme "Topics" has an open change proposal; accept or reject it first',
    );
    // a partial move in the refusal is never shown as applied
    expect(detail(el).querySelector('[role="status"]')).toBeNull();
  });

  it("TestOntologySchemeMove_PlanRefusalShowsTheServerSentence", async () => {
    stub([], (url) =>
      url === "/v1/_ontology/plan"
        ? json({ code: "invalid_request", error: 'move_scheme: scheme "Topics" is retired; unretire it before moving its concepts' }, 400)
        : undefined,
    );
    vi.stubGlobal("confirm", vi.fn(() => true));
    const el = await mount(operator);
    await selectScheme(el, "Topics");
    await click(buttonByText(detail(el), "Move into a document"));
    expect(el.querySelector(".settings-error")?.textContent).toBe(
      'The scheme was not moved: move_scheme: scheme "Topics" is retired; unretire it before moving its concepts',
    );
  });
});

describe("moving a scheme in the pseudo-locale", () => {
  const pseudo = (node: ReactNode) => (
    <LoomcycleI18nProvider locale={PSEUDO_LOCALE} catalogs={[pseudoBundle(NAMESPACE, en)]}>
      {node}
    </LoomcycleI18nProvider>
  );
  const ALLOW: (string | RegExp)[] = [
    "a warning from the server",
    /\b(Topics|Grades|Risk|Credit|doc-new|doc-grades|doc-onto|classes|schemes)\b/g,
    "/memory/ontology",
    "Collapse the",
    "Show the",
    "Breadcrumb",
    /^(expand|collapse)$/,
  ];

  it("TestOntologySchemeMove_HasNoUntranslatedText", async () => {
    stub([], (url) => {
      if (url === "/v1/_ontology/plan") return json(plan("fp1"));
      if (url === "/v1/_ontology/schemes/move") return json(moved);
      return undefined;
    });
    const confirm = vi.fn((_text: string) => true);
    vi.stubGlobal("confirm", confirm);
    const el = await mount(operator, pseudo);
    const rows = () => Array.from(el.querySelectorAll<HTMLElement>('[role="treeitem"] > .etree-row'));
    const topics = rows().find((r) => r.querySelector(".etree-name")?.textContent === "Topics");
    await click(topics);
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    // The move button is the one after delete (retire, delete, move).
    const move = detail(el).querySelector("button.danger")?.nextElementSibling;
    expect(move?.tagName).toBe("BUTTON");
    await click(move);
    expect(confirm).toHaveBeenCalledTimes(1);
    // the result shown on the scheme (the warning's text is the server's)
    expect(detail(el).querySelector('[role="status"]')).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
  });
});
