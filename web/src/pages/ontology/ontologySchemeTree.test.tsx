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

// The taxonomy tree editor (RFC HU P3): a scheme's Tree tab lists its concepts as the
// P1 tree, and an operator's gestures — rename, move, merge, retire — are each planned,
// confirmed against the plan and applied with its fingerprint (planned again once on
// plan_stale). Adding needs no plan; a split adds concepts, then moves documents in one
// placements call. Every drag has a picker, and a locked concept offers nothing.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const operator = { tenant_id: "t", subject: "ops", scopes: ["substrate:tenant"], is_admin: false, legacy: false } as Principal;
const member = { tenant_id: "t", subject: "m", scopes: [], is_admin: false, legacy: false } as Principal;

const concept = (path: string[], id: string, extra: Record<string, unknown> = {}) => ({
  scheme: "Topics",
  name: path[path.length - 1],
  path,
  tag: ["topics", ...path].join("/"),
  chunk_id: id,
  ...extra,
});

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
    {
      name: "Topics",
      chunk_id: "s-topics",
      concepts: [
        concept(["Risk"], "k-risk"),
        concept(["Risk", "Credit"], "k-credit"),
        concept(["Reporting"], "k-reporting"),
        concept(["Fixed"], "k-fixed", { locked: true }),
      ],
    },
  ],
} as OntologyResponse;

const node = (name: string, id: string, extra: Record<string, unknown> = {}) => ({
  chunk_id: id,
  tag: `topics/${name}`,
  name,
  members: 2,
  direct_members: 2,
  ...extra,
});

const treeTop = {
  tenant: "t",
  scheme: { name: "Topics", chunk_id: "s-topics", members: 5, unplaced: 2 },
  children: [
    node("Risk", "k-risk", { has_children: true, tag: "topics/Risk" }),
    node("Reporting", "k-reporting", { tag: "topics/Reporting" }),
    node("Fixed", "k-fixed", { tag: "topics/Fixed" }),
  ],
  documents: [],
};
const treeRisk = {
  ...treeTop,
  node: node("Risk", "k-risk", { tag: "topics/Risk" }),
  children: [node("Credit", "k-credit", { tag: "topics/Risk/Credit" })],
  documents: [
    { document_id: "d1", title: "Memo one", placement: { status: "asserted", method: "manual" } },
    { document_id: "d2", title: "Memo two", placement: { status: "proposed", method: "rule:assign" } },
  ],
};

const plan = (fingerprint: string, op: string, entry = "k-risk") => ({
  fingerprint,
  complete: true,
  changes: [
    {
      op,
      entry: { chunk_id: entry, name: "Risk", section: "schemes", kind: "concept" },
      risk: "stales",
      counts: { concept_tags: { n: 3, effect: "stale", tenant_scope: 3 } },
    },
  ],
});

type Call = { url: string; body?: Record<string, unknown> };
const json = (v: unknown, status = 200) => new Response(JSON.stringify(v), { status });

// stub answers the tree, the chunk reads and the writes the gestures make; answer
// overrides any of them.
function stub(calls: Call[], answer: (url: string, body?: Record<string, unknown>) => Response | undefined = () => undefined) {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const body = init?.body ? (JSON.parse(String(init.body)) as Record<string, unknown>) : undefined;
      calls.push({ url, body });
      const a = answer(url, body);
      if (a) return a;
      if (url.startsWith("/v1/_ontology/schemes/tree")) {
        const q = new URLSearchParams(url.split("?")[1]);
        return json(q.get("node") === "k-risk" ? treeRisk : treeTop);
      }
      if (url === "/v1/_document") {
        switch (body?.op) {
          case "get_chunk":
            return json({ id: body.id, document_id: "doc-onto", title: "x", position: 0, revision: 4, body: "" });
          case "create_chunk":
            return json({ id: `new-${String(body.title)}`, document_id: body.document_id, title: body.title, revision: 1 });
          default:
            return json({ ok: true });
        }
      }
      if (url === "/v1/_ontology/job") return json({ tenant: "t", job: null });
      if (url.startsWith("/v1/_ontology")) return json(ontology);
      return new Response("404 page not found", { status: 404 });
    }),
  );
}

async function settle() {
  for (let i = 0; i < 8; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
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
  expect(b).toBeTruthy();
  await act(async () => (b as HTMLElement).click());
  await settle();
}
const rowNamed = (scope: Element, name: string) =>
  Array.from(scope.querySelectorAll<HTMLElement>('[role="treeitem"] > .etree-row')).find(
    (r) => r.querySelector(".etree-name")?.textContent === name,
  );
const detail = (el: HTMLElement) => el.querySelector(".console-detail") as HTMLElement;
const tree = (el: HTMLElement) => detail(el).querySelector(".onto-scheme-tree") as HTMLElement;
const buttonByText = (scope: Element, label: string) =>
  Array.from(scope.querySelectorAll("button")).find((b) => b.textContent === label);

async function openTree(el: HTMLElement) {
  await click(rowNamed(el, "Topics"));
  await click(buttonByText(detail(el), "Tree"));
}
async function selectConcept(el: HTMLElement, name: string) {
  await click(rowNamed(tree(el), name));
}
async function typeInto(input: HTMLInputElement, value: string) {
  await act(async () => {
    const set = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!;
    set.call(input, value);
    input.dispatchEvent(new Event("input", { bubbles: true }));
  });
}
// goesTo is the split panel's select for one document.
const goesTo = (form: Element, title: string) =>
  Array.from(form.querySelectorAll("select")).find((s) => s.getAttribute("aria-label") === `where "${title}" goes`)!;
async function choose(select: HTMLSelectElement, value: string) {
  await act(async () => {
    const set = Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, "value")!.set!;
    set.call(select, value);
    select.dispatchEvent(new Event("change", { bubbles: true }));
  });
}
async function submit(form: Element | null) {
  await act(async () => (form as HTMLFormElement).requestSubmit());
  await settle();
}
async function drag(from: HTMLElement, to: HTMLElement, altKey = false) {
  await act(async () => {
    from.dispatchEvent(new Event("dragstart", { bubbles: true }));
    to.dispatchEvent(new Event("dragover", { bubbles: true, cancelable: true }));
    const drop = new Event("drop", { bubbles: true, cancelable: true });
    Object.defineProperty(drop, "altKey", { value: altKey });
    to.dispatchEvent(drop);
  });
  await settle();
}
const docOps = (calls: Call[], op: string) => calls.filter((c) => c.url === "/v1/_document" && c.body?.op === op).map((c) => c.body);
const plans = (calls: Call[]) => calls.filter((c) => c.url === "/v1/_ontology/plan").map((c) => c.body);

describe("the scheme tree", () => {
  it("TestSchemeTree_TreeTabListsTheTopLevelWithProposedPlacementsCounted", async () => {
    const calls: Call[] = [];
    stub(calls);
    const el = await mount(operator);
    await openTree(el);
    expect(calls.some((c) => c.url === "/v1/_ontology/schemes/tree?scheme=Topics&include_proposed=true")).toBe(true);
    expect(rowNamed(tree(el), "Risk")).toBeDefined();
    expect(rowNamed(tree(el), "Reporting")).toBeDefined();
    expect(tree(el).textContent).toContain("Documents placed in the scheme: 5; unplaced: 2.");
    // a concept's own documents are listed when it is selected, proposed ones marked
    await selectConcept(el, "Risk");
    const docs = tree(el).querySelector(".onto-tree-docs")!;
    expect(docs.textContent).toContain("Memo one");
    expect(docs.textContent).toContain("Memo twoproposed");
  });

  it("TestSchemeTree_RenamePlansConfirmsAndAppliesWithTheFingerprint", async () => {
    const calls: Call[] = [];
    stub(calls, (url) => (url === "/v1/_ontology/plan" ? json(plan("fp1", "rename")) : undefined));
    const confirm = vi.fn((_t: string) => true);
    vi.stubGlobal("confirm", confirm);
    const el = await mount(operator);
    await openTree(el);
    await selectConcept(el, "Risk");
    await click(buttonByText(tree(el), "Rename"));
    const form = tree(el).querySelector("form")!;
    await typeInto(form.querySelector("input")!, "Risks");
    await submit(form);

    expect(plans(calls)).toEqual([{ changes: [{ op: "rename", entry: "k-risk", name: "Risks" }] }]);
    expect(confirm.mock.calls[0][0]).toContain('Rename concept "Risk" to "Risks"?');
    expect(confirm.mock.calls[0][0]).toContain("Risk: stales.");
    expect(confirm.mock.calls[0][0]).toContain("concept tags: 3");
    expect(docOps(calls, "update_chunk")).toEqual([
      { op: "update_chunk", id: "k-risk", revision: 4, scope: "tenant", title: "Risks", plan_fingerprint: "fp1" },
    ]);
    expect(tree(el).querySelector('[role="status"]')?.textContent).toBe('Renamed to "Risks".');
  });

  it("TestSchemeTree_DeclinedPlanAppliesNothing", async () => {
    const calls: Call[] = [];
    stub(calls, (url) => (url === "/v1/_ontology/plan" ? json(plan("fp1", "retire")) : undefined));
    vi.stubGlobal("confirm", vi.fn(() => false));
    const el = await mount(operator);
    await openTree(el);
    await selectConcept(el, "Risk");
    await click(buttonByText(tree(el), "Retire"));
    expect(plans(calls)).toEqual([{ changes: [{ op: "retire", entry: "k-risk" }] }]);
    expect(docOps(calls, "update_chunk")).toEqual([]);
  });

  it("TestSchemeTree_MovePickerReplansOnceWhenThePlanIsStale", async () => {
    const calls: Call[] = [];
    let n = 0;
    stub(calls, (url, body) => {
      if (url === "/v1/_ontology/plan") return json(plan(`fp${++n}`, "move"));
      if (url === "/v1/_document" && body?.op === "move_chunk" && body.plan_fingerprint === "fp1")
        return json({ code: "plan_stale", error: "the ontology changed", fingerprint: "fp2" }, 409);
      return undefined;
    });
    const confirm = vi.fn((_t: string) => true);
    vi.stubGlobal("confirm", confirm);
    const el = await mount(operator);
    await openTree(el);
    await selectConcept(el, "Risk");
    await click(buttonByText(tree(el), "Move to…"));
    const select = tree(el).querySelector("form select") as HTMLSelectElement;
    // the keyboard picker offers the top and every concept outside the moved one's
    // subtree; a locked one may take a narrower concept
    expect(Array.from(select.options).map((o) => o.textContent)).toEqual(["the top of the scheme", "Reporting", "Fixed"]);
    await choose(select, "k-reporting");
    await submit(tree(el).querySelector("form"));

    expect(plans(calls)).toEqual([
      { changes: [{ op: "move", entry: "k-risk", parent: "k-reporting" }] },
      { changes: [{ op: "move", entry: "k-risk", parent: "k-reporting" }] },
    ]);
    expect(confirm).toHaveBeenCalledTimes(2);
    expect(docOps(calls, "move_chunk").map((b) => b?.plan_fingerprint)).toEqual(["fp1", "fp2"]);
    expect(detail(el).querySelector(".settings-error")).toBeNull();
    expect(tree(el).querySelector('[role="status"]')?.textContent).toBe('Moved "Risk" under "Reporting".');
  });

  it("TestSchemeTree_DropMovesAndAltDropMerges", async () => {
    const calls: Call[] = [];
    stub(calls, (url, body) => {
      if (url === "/v1/_ontology/plan") {
        const ch = (body?.changes as { op: string }[])[0];
        return json(plan("fp-" + ch.op, ch.op, "k-reporting"));
      }
      return undefined;
    });
    vi.stubGlobal("confirm", vi.fn(() => true));
    const el = await mount(operator);
    await openTree(el);
    await drag(rowNamed(tree(el), "Reporting")!, rowNamed(tree(el), "Risk")!);
    expect(plans(calls)).toEqual([{ changes: [{ op: "move", entry: "k-reporting", parent: "k-risk" }] }]);
    expect(docOps(calls, "move_chunk")).toEqual([
      { op: "move_chunk", id: "k-reporting", new_parent_id: "k-risk", scope: "tenant", plan_fingerprint: "fp-move" },
    ]);

    await drag(rowNamed(tree(el), "Reporting")!, rowNamed(tree(el), "Risk")!, true);
    expect(plans(calls)[1]).toEqual({ changes: [{ op: "merge", entry: "k-reporting", into: "k-risk" }] });
    expect(docOps(calls, "update_chunk")).toEqual([
      { op: "update_chunk", id: "k-reporting", scope: "tenant", merge_into: "k-risk", plan_fingerprint: "fp-merge" },
    ]);
  });

  it("TestSchemeTree_DropOnTheSchemeMovesToTheTopOfAnInlineScheme", async () => {
    const calls: Call[] = [];
    stub(calls, (url) => (url === "/v1/_ontology/plan" ? json(plan("fp1", "move", "k-credit")) : undefined));
    vi.stubGlobal("confirm", vi.fn(() => true));
    const el = await mount(operator);
    await openTree(el);
    // open Risk to reach Credit
    await click(rowNamed(tree(el), "Risk")!.querySelector(".etree-caret"));
    await drag(rowNamed(tree(el), "Credit")!, rowNamed(tree(el), "Topics")!);
    expect(plans(calls)).toEqual([{ changes: [{ op: "move", entry: "k-credit", parent: "s-topics" }] }]);
  });

  it("TestSchemeTree_DropIntoItsOwnSubtreeIsNotTaken", async () => {
    const calls: Call[] = [];
    stub(calls);
    const el = await mount(operator);
    await openTree(el);
    await click(rowNamed(tree(el), "Risk")!.querySelector(".etree-caret"));
    await drag(rowNamed(tree(el), "Risk")!, rowNamed(tree(el), "Credit")!);
    // nor is a top concept dropped on the scheme, where it already is
    await drag(rowNamed(tree(el), "Risk")!, rowNamed(tree(el), "Topics")!);
    expect(plans(calls)).toEqual([]);
  });

  it("TestSchemeTree_MergeRefusedAtThePlanShowsTheReasonAndAppliesNothing", async () => {
    // Before the concept merge lands (#3453), the plan refuses a concept merge; the
    // gesture shows the refusal and never sends merge_into.
    const calls: Call[] = [];
    stub(calls, (url) =>
      url === "/v1/_ontology/plan"
        ? json({ code: "listed_only", error: "merge: only two classes merge; this entry is a concept" }, 422)
        : undefined,
    );
    const confirm = vi.fn(() => true);
    vi.stubGlobal("confirm", confirm);
    const el = await mount(operator);
    await openTree(el);
    await selectConcept(el, "Risk");
    await click(buttonByText(tree(el), "Merge into…"));
    const select = tree(el).querySelector("form select") as HTMLSelectElement;
    expect(Array.from(select.options).map((o) => o.value)).toEqual(["k-reporting"]);
    await submit(tree(el).querySelector("form"));

    expect(plans(calls)).toEqual([{ changes: [{ op: "merge", entry: "k-risk", into: "k-reporting" }] }]);
    expect(confirm).not.toHaveBeenCalled();
    expect(docOps(calls, "update_chunk")).toEqual([]);
    expect(tree(el).querySelector(".settings-error")?.textContent).toContain("only two classes merge");
  });

  it("TestSchemeTree_LockedConceptOffersNoGestureButAdd", async () => {
    stub([]);
    const el = await mount(operator);
    await openTree(el);
    await selectConcept(el, "Fixed");
    for (const label of ["Rename", "Move to…", "Merge into…", "Split…", "Retire"]) {
      const b = buttonByText(tree(el), label) as HTMLButtonElement;
      expect(b.disabled).toBe(true);
      expect(b.title).toContain("is locked (@locked)");
    }
    expect((buttonByText(tree(el), "Add concept") as HTMLButtonElement).disabled).toBe(false);
    expect(rowNamed(tree(el), "Fixed")!.getAttribute("draggable")).toBe("false");
    expect(rowNamed(tree(el), "Risk")!.getAttribute("draggable")).toBe("true");
  });

  it("TestSchemeTree_MemberSeesTheTreeButNoGestures", async () => {
    stub([]);
    const el = await mount(member);
    await openTree(el);
    expect(rowNamed(tree(el), "Risk")).toBeDefined();
    await selectConcept(el, "Risk");
    expect(buttonByText(tree(el), "Rename")).toBeUndefined();
    expect(buttonByText(tree(el), "Add concept")).toBeUndefined();
    expect(rowNamed(tree(el), "Risk")!.getAttribute("draggable")).toBe("false");
  });

  it("TestSchemeTree_AddConceptCreatesAChunkUnderTheSelectedConceptWithoutAPlan", async () => {
    const calls: Call[] = [];
    stub(calls);
    const el = await mount(operator);
    await openTree(el);
    await selectConcept(el, "Risk");
    await click(buttonByText(tree(el), "Add concept"));
    const form = tree(el).querySelector("form")!;
    await typeInto(form.querySelector("input")!, "Market");
    await submit(form);
    expect(plans(calls)).toEqual([]);
    expect(docOps(calls, "create_chunk")).toEqual([
      { op: "create_chunk", document_id: "doc-onto", parent_id: "k-risk", title: "Market", scope: "tenant" },
    ]);
    expect(tree(el).querySelector('[role="status"]')?.textContent).toBe('Added concept "Market".');
  });

  it("TestSchemeTree_SplitAddsTheConceptsThenMovesTheChosenDocuments", async () => {
    const calls: Call[] = [];
    stub(calls, (url) =>
      url === "/v1/_ontology/placements"
        ? json({ tenant: "t", scheme: "Topics", dry_run: false, results: [], counts: { moved: 1 } })
        : undefined,
    );
    const confirm = vi.fn((_t: string) => true);
    vi.stubGlobal("confirm", confirm);
    const el = await mount(operator);
    await openTree(el);
    await selectConcept(el, "Risk");
    await click(buttonByText(tree(el), "Split…"));
    const form = tree(el).querySelector("form.onto-split")!;
    const inputs = form.querySelectorAll("input");
    await typeInto(inputs[0], "Market");
    await typeInto(inputs[1], "Liquidity");
    await choose(goesTo(form, "Memo one"), "1");
    await submit(form);

    expect(confirm.mock.calls[0][0]).toContain('Split "Risk"? New concepts under it: Market, Liquidity. Documents moved to them: 1.');
    expect(docOps(calls, "create_chunk").map((b) => [b?.parent_id, b?.title])).toEqual([
      ["k-risk", "Market"],
      ["k-risk", "Liquidity"],
    ]);
    expect(calls.find((c) => c.url === "/v1/_ontology/placements")?.body).toEqual({
      scheme: "Topics",
      changes: [{ document_id: "d1", add: "new-Liquidity", remove: "k-risk" }],
    });
    expect(tree(el).querySelector('[role="status"]')?.textContent).toBe("Added Market, Liquidity. Documents: moved: 1.");
  });

  it("TestSchemeTree_SplitWhoseMoveFailsKeepsTheConceptsAndSaysSo", async () => {
    const calls: Call[] = [];
    stub(calls, (url) =>
      url === "/v1/_ontology/placements" ? json({ code: "invalid_request", error: "placements refused" }, 400) : undefined,
    );
    vi.stubGlobal("confirm", vi.fn(() => true));
    const el = await mount(operator);
    await openTree(el);
    await selectConcept(el, "Risk");
    await click(buttonByText(tree(el), "Split…"));
    const form = tree(el).querySelector("form.onto-split")!;
    await typeInto(form.querySelectorAll("input")[0], "Market");
    await choose(goesTo(form, "Memo two"), "0");
    await submit(form);

    expect(docOps(calls, "create_chunk")).toHaveLength(1);
    const status = tree(el).querySelector('[role="status"]')?.textContent ?? "";
    expect(status).toContain("Added Market, but the documents were not moved");
    expect(status).toContain("placements refused");
  });

  it("TestSchemeTree_SplitSuggestionsFillNamesAndAssignments", async () => {
    const calls: Call[] = [];
    stub(calls, (url, body) =>
      url === "/v1/_document" && body?.op === "node_stats"
        ? json({
            mode: "split",
            splits: [
              {
                node_id: "k-risk",
                name: "Risk",
                tag: "topics/Risk",
                groups: [
                  { key: "g1", name: "rates", terms: ["rates"], members: 1, documents: [{ document_id: "d2", title: "Memo two" }] },
                ],
              },
            ],
          })
        : undefined,
    );
    const el = await mount(operator);
    await openTree(el);
    await selectConcept(el, "Risk");
    await click(buttonByText(tree(el), "Split…"));
    await click(buttonByText(tree(el), "Suggest groups"));
    expect(docOps(calls, "node_stats")).toEqual([{ op: "node_stats", mode: "split", scheme: "Topics", scope: "tenant" }]);
    const form = tree(el).querySelector("form.onto-split")!;
    expect((form.querySelectorAll("input")[0] as HTMLInputElement).value).toBe("rates");
    const two = goesTo(form, "Memo two");
    expect(two.value).toBe("0");
  });

  it("TestSchemeTree_HasNoUntranslatedText", async () => {
    stub([]);
    const pseudo = (n: ReactNode) => (
      <LoomcycleI18nProvider locale={PSEUDO_LOCALE} catalogs={[pseudoBundle(NAMESPACE, en)]}>
        {n}
      </LoomcycleI18nProvider>
    );
    const el = await mount(operator, pseudo);
    const topics = rowNamed(el, "Topics");
    await click(topics);
    const tabs = detail(el).querySelectorAll('[role="tab"]');
    await click(tabs[1]);
    await click(rowNamed(tree(el), "Risk"));
    // stubbed names, and the concept tags a row's title shows as they are
    const allow = [/topics\/\w+/g, /\b(Topics|Risk|Reporting|Fixed|Credit|Memo one|Memo two)\b/g];
    expect(findUntranslatedText(tree(el), { allow })).toEqual([]);
    await click(tree(el).querySelectorAll(".onto-tree-actions button")[3]); // split
    expect(findUntranslatedText(tree(el), { allow })).toEqual([]);
  });
});
