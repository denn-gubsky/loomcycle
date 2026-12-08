// @vitest-environment happy-dom
import { act, type ReactNode } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter, Outlet, Route, Routes } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { LoomcycleI18nProvider, pseudoBundle, PSEUDO_LOCALE } from "@loomcycle/i18n";
import { findUntranslatedText } from "@loomcycle/i18n/testing";
import { NAMESPACE, en } from "../../i18n/en";
import type { OntologyResponse, Principal } from "../../api";
import { defaultSchemeDocPath } from "../../lib/ontologySchemeDocument";
import OntologySection from "../OntologyPage";

// Giving an empty scheme a scheme document of its own from the scheme's detail (RFC GM
// P1.5, POST /v1/_ontology/schemes/document): an operator's button on an in-force,
// unlocked, empty scheme only; optional title and path whose placeholders are the
// server's defaults; a confirmation before the request; a plan refusal asks again and
// only then sends its fingerprint; any other refusal reads as the server's sentence.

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
    { name: "Topics", chunk_id: "s-topics", concepts: [] },
    { name: "Full", chunk_id: "s-full", concepts: [concept("Full", "Risk", "k-risk")] },
    { name: "Grades", chunk_id: "s-grades", document: "doc-grades", concepts: [] },
    { name: "Pinned", chunk_id: "s-pinned", locked: true, concepts: [] },
    { name: "Old", chunk_id: "s-old", entry_status: "retired", concepts: [] },
  ],
} as OntologyResponse;

const created = { scheme: "Topics", document_id: "doc-new", path: "/memory/ontology-schemes/topics", content_version: "c2" };

type Call = { url: string; body?: Record<string, unknown> };
const json = (v: unknown, status = 200) => new Response(JSON.stringify(v), { status });
const DOC_URL = "/v1/_ontology/schemes/document";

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
async function type(input: HTMLInputElement, value: string) {
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, value);
    input.dispatchEvent(new Event("input", { bubbles: true }));
  });
}
const detail = (el: HTMLElement) => el.querySelector(".console-detail") as HTMLElement;
const buttonByText = (scope: Element, label: string) =>
  Array.from(scope.querySelectorAll("button")).find((b) => b.textContent === label);
const inputs = (el: HTMLElement) => Array.from(detail(el).querySelectorAll<HTMLInputElement>(".onto-scheme-doc-form input"));

async function openForm(el: HTMLElement) {
  await selectScheme(el, "Topics");
  await click(buttonByText(detail(el), "Create scheme document"));
}

describe("creating a scheme document", () => {
  it("TestOntologySchemeDocument_OfferedOnlyOnAnUnlockedEmptySchemeInForce", async () => {
    stub([], () => undefined);
    const el = await mount(operator);
    const has = (label: string) => buttonByText(detail(el), label) !== undefined;

    await selectScheme(el, "Topics");
    expect(has("Create scheme document")).toBe(true);
    // one way per state: the empty scheme is not also offered the move
    expect(has("Move into a document")).toBe(false);

    await selectScheme(el, "Full");
    expect(has("Create scheme document")).toBe(false);
    expect(has("Move into a document")).toBe(true);

    await selectScheme(el, "Grades");
    expect(has("Create scheme document")).toBe(false);

    // the route writes @document into the entry, which a lock refuses; the move stays
    await selectScheme(el, "Pinned");
    expect(has("Create scheme document")).toBe(false);
    expect(has("Move into a document")).toBe(true);

    await selectScheme(el, "Old");
    expect(has("Create scheme document")).toBe(false);
  });

  it("TestOntologySchemeDocument_MemberSeesNoButton", async () => {
    stub([], () => undefined);
    const el = await mount(member);
    await selectScheme(el, "Topics");
    expect(buttonByText(detail(el), "Create scheme document")).toBeUndefined();
  });

  it("TestOntologySchemeDocument_ConfirmsSendsAndShowsTheNewDocument", async () => {
    const calls: Call[] = [];
    let made = false;
    stub(calls, (url) => {
      if (url === DOC_URL) {
        made = true;
        return json(created);
      }
      if (url === "/v1/_ontology" && made)
        return json({
          ...ontology,
          schemes: ontology.schemes!.map((s) => (s.name === "Topics" ? { ...s, document: "doc-new" } : s)),
        });
      return undefined;
    });
    const confirm = vi.fn((_text: string) => true);
    vi.stubGlobal("confirm", confirm);
    const el = await mount(operator);
    await openForm(el);

    const [title, path] = inputs(el);
    expect(title.placeholder).toBe("Topics concepts");
    expect(path.placeholder).toBe("/memory/ontology-schemes/topics");
    await type(title, "  Topic list ");
    await click(buttonByText(detail(el), "Create"));

    expect(confirm).toHaveBeenCalledTimes(1);
    expect(confirm.mock.calls[0][0]).toBe(
      'Create the empty scheme document "Topic list" at /memory/ontology-schemes/topics for scheme "Topics"? The scheme entry is pointed at it, and the scheme\'s concepts are kept there from now on.',
    );
    // an empty path is not sent: the server's default applies
    expect(calls.filter((c) => c.url === DOC_URL).map((c) => c.body)).toEqual([{ scheme: "Topics", title: "Topic list" }]);
    const at = calls.findIndex((c) => c.url === DOC_URL);
    expect(calls.slice(at + 1).some((c) => c.url === "/v1/_ontology")).toBe(true);
    expect(detail(el).querySelector('[role="status"]')?.textContent).toBe(
      "Created the scheme document doc-new at /memory/ontology-schemes/topics. The scheme reads its concepts from it now.",
    );
    // the scheme now has its document: linked, and neither the button nor the form remain
    expect(detail(el).querySelector('a[href="/documents/doc-new?scope=tenant"]')).not.toBeNull();
    expect(buttonByText(detail(el), "Create scheme document")).toBeUndefined();
    expect(inputs(el)).toEqual([]);
  });

  it("TestOntologySchemeDocument_DeclineSendsNothing", async () => {
    const calls: Call[] = [];
    stub(calls, () => undefined);
    vi.stubGlobal("confirm", vi.fn(() => false));
    const el = await mount(operator);
    await openForm(el);
    await click(buttonByText(detail(el), "Create"));
    expect(calls.some((c) => c.url === DOC_URL)).toBe(false);
  });

  it("TestOntologySchemeDocument_PlanRefusalAsksAgainBeforeSendingTheFingerprint", async () => {
    const calls: Call[] = [];
    stub(calls, (url, body) => {
      if (url !== DOC_URL) return undefined;
      if (!body?.fingerprint)
        return json({ code: "plan_stale", error: "the ontology changed since the plan; plan again", fingerprint: "fp9" }, 409);
      return json(created);
    });
    const confirm = vi.fn((_text: string) => true);
    vi.stubGlobal("confirm", confirm);
    const el = await mount(operator);
    await openForm(el);
    await type(inputs(el)[1], "/kb/topics");
    await click(buttonByText(detail(el), "Create"));

    expect(confirm).toHaveBeenCalledTimes(2);
    expect(confirm.mock.calls[0][0]).toContain('"Topics concepts" at /kb/topics');
    expect(confirm.mock.calls[1][0]).toBe(
      'The ontology changed, and this write needs its current plan: the ontology changed since the plan; plan again\nCreate the scheme document for scheme "Topics" against the ontology as it is now?',
    );
    expect(calls.filter((c) => c.url === DOC_URL).map((c) => c.body)).toEqual([
      { scheme: "Topics", path: "/kb/topics" },
      { scheme: "Topics", path: "/kb/topics", fingerprint: "fp9" },
    ]);
    expect(el.querySelector(".settings-error")).toBeNull();
    expect(detail(el).querySelector('[role="status"]')?.textContent).toContain("Created the scheme document doc-new");
  });

  it("TestOntologySchemeDocument_DecliningTheSecondQuestionSendsNoFingerprint", async () => {
    const calls: Call[] = [];
    stub(calls, (url) =>
      url === DOC_URL ? json({ code: "plan_required", error: "a plan is required", fingerprint: "fp9" }, 409) : undefined,
    );
    const confirm = vi.fn().mockReturnValueOnce(true).mockReturnValueOnce(false);
    vi.stubGlobal("confirm", confirm);
    const el = await mount(operator);
    await openForm(el);
    await click(buttonByText(detail(el), "Create"));
    expect(confirm).toHaveBeenCalledTimes(2);
    expect(calls.filter((c) => c.url === DOC_URL)).toHaveLength(1);
    expect(el.querySelector(".settings-error")).toBeNull();
    expect(detail(el).querySelector('[role="status"]')).toBeNull();
  });

  it("TestOntologySchemeDocument_RefusalShowsTheServerSentence", async () => {
    stub([], (url) =>
      url === DOC_URL
        ? json({ code: "scheme_not_empty", error: 'scheme "Topics" is not empty: 1 chunk under its entry (proposals included)' }, 409)
        : undefined,
    );
    vi.stubGlobal("confirm", vi.fn(() => true));
    const el = await mount(operator);
    await openForm(el);
    await click(buttonByText(detail(el), "Create"));
    expect(el.querySelector(".settings-error")?.textContent).toBe(
      'The scheme document was not created: scheme "Topics" is not empty: 1 chunk under its entry (proposals included)',
    );
    expect(detail(el).querySelector('[role="status"]')).toBeNull();
    // the form stays open with what was typed, to correct and send again
    expect(inputs(el)).toHaveLength(2);
  });

  it("TestOntologySchemeDocument_CancelClosesTheForm", async () => {
    stub([], () => undefined);
    const el = await mount(operator);
    await openForm(el);
    expect(inputs(el)).toHaveLength(2);
    await click(buttonByText(detail(el), "Cancel"));
    expect(inputs(el)).toEqual([]);
  });
});

describe("defaultSchemeDocPath", () => {
  it("TestDefaultSchemeDocPath_SlugsAsTheServerDoes", () => {
    expect(defaultSchemeDocPath("/memory/ontology", "Risk Topics!")).toBe("/memory/ontology-schemes/risk-topics");
    expect(defaultSchemeDocPath("/memory/ontology/", "a.b_c")).toBe("/memory/ontology-schemes/a.b_c");
    // no slug characters: no default, the operator must give a path
    expect(defaultSchemeDocPath("/memory/ontology", "Тема")).toBe("");
  });
});

describe("creating a scheme document in the pseudo-locale", () => {
  const pseudo = (node: ReactNode) => (
    <LoomcycleI18nProvider locale={PSEUDO_LOCALE} catalogs={[pseudoBundle(NAMESPACE, en)]}>
      {node}
    </LoomcycleI18nProvider>
  );
  // The whole strings first: each entry strips its match before the next is tried.
  const ALLOW: (string | RegExp)[] = [
    // the server's default title, which is English whatever the locale
    "Topics concepts",
    "/memory/ontology-schemes/topics",
    "/memory/ontology",
    /\b(Topics|Full|Grades|Pinned|Old|Risk|doc-new|doc-onto|classes|schemes)\b/g,
    "Collapse the",
    "Show the",
    "Breadcrumb",
    /^(expand|collapse)$/,
  ];

  it("TestOntologySchemeDocument_HasNoUntranslatedText", async () => {
    stub([], (url) => (url === DOC_URL ? json(created) : undefined));
    vi.stubGlobal("confirm", vi.fn(() => true));
    const el = await mount(operator, pseudo);
    const topics = Array.from(el.querySelectorAll<HTMLElement>('[role="treeitem"] > .etree-row')).find(
      (r) => r.querySelector(".etree-name")?.textContent === "Topics",
    );
    await click(topics);
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    // The create button is the one after delete (retire, delete, create).
    await click(detail(el).querySelector("button.danger")?.nextElementSibling);
    expect(inputs(el)).toHaveLength(2);
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
    await click(detail(el).querySelector('.onto-scheme-doc-form button[type="submit"]'));
    expect(detail(el).querySelector('[role="status"]')).not.toBeNull();
    expect(findUntranslatedText(el, { allow: ALLOW })).toEqual([]);
  });
});
