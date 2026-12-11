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
    { document_id: "d1", title: "Memo one", placement: { status: "asserted", method: "manual" }, also: ["topics/Reporting"] },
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

// Placement editing (plan §3.5): the selected concept's documents are added, moved and
// removed through one placements call each, previewed by a dry run; a proposed placement
// is accepted or rejected in place through the review queue's ruling.
describe("placement editing on the scheme tree", () => {
  const placementsCalls = (calls: Call[]) => calls.filter((c) => c.url === "/v1/_ontology/placements").map((c) => c.body);
  const rulings = (calls: Call[]) => calls.filter((c) => c.url === "/v1/_statements/rule").map((c) => c.body);
  const docs = (el: HTMLElement) => tree(el).querySelector(".onto-tree-docs") as HTMLElement;
  const docRow = (el: HTMLElement, title: string) =>
    Array.from(docs(el).querySelectorAll<HTMLElement>("li")).find((li) => li.querySelector(".onto-tree-doc-title")?.textContent === title)!;
  const pick = async (el: HTMLElement, title: string) =>
    click(docRow(el, title).querySelector<HTMLInputElement>('input[type="checkbox"]'));
  // outcomesFor answers a placements call with one outcome per change, dry or not.
  const outcomesFor = (outcome: (i: number) => { outcome: string; reason?: string; detail?: string }) =>
    (url: string, body?: Record<string, unknown>) => {
      if (url !== "/v1/_ontology/placements") return undefined;
      const changes = body!.changes as { document_id: string }[];
      const results = changes.map((ch, i) => ({ index: i, document_id: ch.document_id, ...outcome(i) }));
      const counts: Record<string, number> = {};
      for (const r of results) counts[r.outcome] = (counts[r.outcome] ?? 0) + 1;
      return json({ tenant: "t", scheme: "Topics", dry_run: !!body!.dry_run, results, counts });
    };

  it("TestPlacements_DropAddsTheDocumentAndAltDropMovesIt", async () => {
    const calls: Call[] = [];
    stub(calls, outcomesFor(() => ({ outcome: "added" })));
    const confirm = vi.fn((_t: string) => true);
    vi.stubGlobal("confirm", confirm);
    const el = await mount(operator);
    await openTree(el);
    await selectConcept(el, "Risk");

    await drag(docRow(el, "Memo one"), rowNamed(tree(el), "Reporting")!);
    expect(placementsCalls(calls)).toEqual([
      { scheme: "Topics", changes: [{ document_id: "d1", add: "k-reporting" }], dry_run: true },
      { scheme: "Topics", changes: [{ document_id: "d1", add: "k-reporting" }] },
    ]);
    expect(confirm.mock.calls[0][0]).toBe(
      'Add 1 document of "Risk" to "Reporting"? It stays on "Risk" too.\nWhat each change would come to: added: 1.',
    );
    expect(tree(el).querySelector('[role="status"]')?.textContent).toBe("Placements changed: added: 1.");

    await drag(docRow(el, "Memo one"), rowNamed(tree(el), "Reporting")!, true);
    expect(placementsCalls(calls).slice(2)).toEqual([
      { scheme: "Topics", changes: [{ document_id: "d1", add: "k-reporting", remove: "k-risk" }], dry_run: true },
      { scheme: "Topics", changes: [{ document_id: "d1", add: "k-reporting", remove: "k-risk" }] },
    ]);
  });

  it("TestPlacements_DropOnTheConceptItCameFromIsNotTaken", async () => {
    const calls: Call[] = [];
    stub(calls);
    const el = await mount(operator);
    await openTree(el);
    await selectConcept(el, "Risk");
    await drag(docRow(el, "Memo one"), rowNamed(tree(el), "Risk")!);
    expect(placementsCalls(calls)).toEqual([]);
  });

  it("TestPlacements_BulkMoveFromThePickerIsOneCallAndShowsEachRefusalInline", async () => {
    const calls: Call[] = [];
    stub(calls, outcomesFor((i) => (i === 0 ? { outcome: "moved" } : { outcome: "refused", reason: "not_projected" })));
    const confirm = vi.fn((_t: string) => true);
    vi.stubGlobal("confirm", confirm);
    const el = await mount(operator);
    await openTree(el);
    await selectConcept(el, "Risk");
    await click(Array.from(docs(el).querySelectorAll("label")).find((l) => l.textContent === "Pick all")?.querySelector("input"));
    expect(docs(el).textContent).toContain("2 picked");
    await click(buttonByText(docs(el), "Move to…"));
    const form = tree(el).querySelector("form")!;
    expect(form.textContent).toContain("Move 2 documents to");
    // documents may go to a narrower concept of the one they are on
    expect(Array.from(form.querySelectorAll("option")).map((o) => o.textContent)).toEqual(["Risk › Credit", "Reporting", "Fixed"]);
    await choose(form.querySelector("select")!, "k-reporting");
    await submit(form);

    expect(placementsCalls(calls)).toEqual([
      {
        scheme: "Topics",
        changes: [
          { document_id: "d1", add: "k-reporting", remove: "k-risk" },
          { document_id: "d2", add: "k-reporting", remove: "k-risk" },
        ],
        dry_run: true,
      },
      {
        scheme: "Topics",
        changes: [
          { document_id: "d1", add: "k-reporting", remove: "k-risk" },
          { document_id: "d2", add: "k-reporting", remove: "k-risk" },
        ],
      },
    ]);
    expect(confirm.mock.calls[0][0]).toContain("moved: 1, refused: 1");
    expect(docRow(el, "Memo two").querySelector(".onto-tree-refusal")?.textContent).toBe(
      "Refused: the scheme does not arrange documents of this class",
    );
    expect(docRow(el, "Memo one").querySelector(".onto-tree-refusal")).toBeNull();
    expect(docs(el).textContent).toContain("0 picked");
  });

  it("TestPlacements_RemoveOneDocumentAfterItsDryRun", async () => {
    const calls: Call[] = [];
    stub(calls, outcomesFor(() => ({ outcome: "removed" })));
    vi.stubGlobal("confirm", vi.fn(() => true));
    const el = await mount(operator);
    await openTree(el);
    await selectConcept(el, "Risk");
    // a proposed placement is ruled on, not removed
    expect(buttonByText(docRow(el, "Memo two"), "Remove")).toBeUndefined();
    await click(buttonByText(docRow(el, "Memo one"), "Remove"));
    expect(placementsCalls(calls)).toEqual([
      { scheme: "Topics", changes: [{ document_id: "d1", remove: "k-risk" }], dry_run: true },
      { scheme: "Topics", changes: [{ document_id: "d1", remove: "k-risk" }] },
    ]);
  });

  it("TestPlacements_DeclinedPreviewWritesNothing", async () => {
    const calls: Call[] = [];
    stub(calls, outcomesFor(() => ({ outcome: "removed" })));
    vi.stubGlobal("confirm", vi.fn(() => false));
    const el = await mount(operator);
    await openTree(el);
    await selectConcept(el, "Risk");
    await click(buttonByText(docRow(el, "Memo one"), "Remove"));
    expect(placementsCalls(calls).map((b) => b?.dry_run)).toEqual([true]);
  });

  it("TestPlacements_DryRunWithNothingToWriteIsNotSentAgainAndShowsTheRuntimeReason", async () => {
    const calls: Call[] = [];
    // a reason this client does not know is shown as the runtime sent it
    stub(calls, outcomesFor(() => ({ outcome: "refused", reason: "quota_reached", detail: "500 a day" })));
    const confirm = vi.fn(() => true);
    vi.stubGlobal("confirm", confirm);
    const el = await mount(operator);
    await openTree(el);
    await selectConcept(el, "Risk");
    await click(buttonByText(docRow(el, "Memo one"), "Remove"));
    expect(placementsCalls(calls).map((b) => b?.dry_run)).toEqual([true]);
    expect(confirm).not.toHaveBeenCalled();
    expect(docRow(el, "Memo one").querySelector(".onto-tree-refusal")?.textContent).toBe("Refused: quota_reached (500 a day)");
    expect(tree(el).querySelector('[role="status"]')?.textContent).toBe("Nothing to change: refused: 1.");
  });

  const queue = (to: string) => ({
    tenant: "t",
    scope: "tenant",
    statements: [{ id: "st-other", from_id: "r2", to_id: "k-reporting", kind: "subject", status: "proposed" }, { id: "st-2", from_id: "r2", to_id: to, kind: "subject", status: "proposed" }],
  });
  const ruling = (body: Record<string, unknown> | undefined, extra: Record<string, unknown> = {}) =>
    json({ tenant: "t", scope: "tenant", action: body?.action, dry_run: body?.dry_run, matched: 1, selected: 1, skipped: 0, to_rule: 1, ruled: body?.dry_run ? 0 : 1, failed: 0, breakdown: [], ...extra });

  it("TestPlacements_AcceptRulesTheProposedStatementInPlace", async () => {
    const calls: Call[] = [];
    stub(calls, (url, body) => {
      if (url.startsWith("/v1/_statements/review")) return json(queue("k-risk"));
      if (url === "/v1/_statements/rule") return ruling(body);
      return undefined;
    });
    const el = await mount(operator);
    await openTree(el);
    await selectConcept(el, "Risk");
    await click(buttonByText(docRow(el, "Memo two"), "Accept"));

    expect(calls.find((c) => c.url.startsWith("/v1/_statements/review"))?.url).toBe(
      "/v1/_statements/review?status=proposed&kind_exact=subject&from_document_id=d2&limit=100",
    );
    // the statement placing it on this concept, not its other proposal
    expect(rulings(calls)).toEqual([
      { action: "accept", ids: ["st-2"], dry_run: true },
      { action: "accept", ids: ["st-2"], dry_run: false, expect_count: 1 },
    ]);
    expect(placementsCalls(calls)).toEqual([]);
    expect(tree(el).querySelector('[role="status"]')?.textContent).toBe('Accepted "Memo two" on "Risk".');
  });

  it("TestPlacements_RejectAsksWhyAndRulesWithTheReason", async () => {
    const calls: Call[] = [];
    stub(calls, (url, body) => {
      if (url.startsWith("/v1/_statements/review")) return json(queue("k-risk"));
      if (url === "/v1/_statements/rule") return ruling(body);
      return undefined;
    });
    const el = await mount(operator);
    await openTree(el);
    await selectConcept(el, "Risk");
    await click(buttonByText(docRow(el, "Memo two"), "Reject"));
    const form = docRow(el, "Memo two").querySelector("form")!;
    expect((buttonByText(form, "Reject") as HTMLButtonElement).disabled).toBe(true);
    await typeInto(form.querySelector("input")!, "about reporting, not risk");
    await submit(form);
    expect(rulings(calls)).toEqual([
      { action: "reject", ids: ["st-2"], reason: "about reporting, not risk", dry_run: true },
      { action: "reject", ids: ["st-2"], reason: "about reporting, not risk", dry_run: false, expect_count: 1 },
    ]);
    expect(docRow(el, "Memo two").querySelector("form")).toBeNull();
  });

  it("TestPlacements_RefusedRulingIsShownOnTheDocumentAndNotSentForReal", async () => {
    const calls: Call[] = [];
    stub(calls, (url, body) => {
      if (url.startsWith("/v1/_statements/review")) return json(queue("k-risk"));
      if (url === "/v1/_statements/rule")
        return ruling(body, { to_rule: 0, failed: 1, items: [{ id: "st-2", error: "not_a_proposal", message: "the statement is rejected" }] });
      return undefined;
    });
    const el = await mount(operator);
    await openTree(el);
    await selectConcept(el, "Risk");
    await click(buttonByText(docRow(el, "Memo two"), "Accept"));
    expect(rulings(calls).map((b) => b?.dry_run)).toEqual([true]);
    expect(docRow(el, "Memo two").querySelector(".onto-tree-refusal")?.textContent).toBe(
      "Refused: not_a_proposal (the statement is rejected)",
    );
  });

  it("TestPlacements_ProposalGoneFromTheQueueIsRefusedWithoutARuling", async () => {
    const calls: Call[] = [];
    stub(calls, (url) => (url.startsWith("/v1/_statements/review") ? json(queue("k-elsewhere")) : undefined));
    const el = await mount(operator);
    await openTree(el);
    await selectConcept(el, "Risk");
    await click(buttonByText(docRow(el, "Memo two"), "Accept"));
    expect(rulings(calls)).toEqual([]);
    expect(tree(el).querySelector(".settings-error")?.textContent).toContain("no longer in the review queue");
  });

  it("TestPlacements_MemberSeesDocumentsButNoPlacementControls", async () => {
    stub([]);
    const el = await mount(member);
    await openTree(el);
    await selectConcept(el, "Risk");
    expect(docs(el).textContent).toContain("Memo one");
    expect(docs(el).querySelector('input[type="checkbox"]')).toBeNull();
    expect(buttonByText(docs(el), "Remove")).toBeUndefined();
    expect(buttonByText(docs(el), "Accept")).toBeUndefined();
    expect(docRow(el, "Memo one").getAttribute("draggable")).toBe("false");
  });

  it("TestPlacements_HaveNoUntranslatedText", async () => {
    stub([], outcomesFor(() => ({ outcome: "refused", reason: "retired" })));
    const pseudo = (n: ReactNode) => (
      <LoomcycleI18nProvider locale={PSEUDO_LOCALE} catalogs={[pseudoBundle(NAMESPACE, en)]}>
        {n}
      </LoomcycleI18nProvider>
    );
    const el = await mount(operator, pseudo);
    await click(rowNamed(el, "Topics"));
    await click(detail(el).querySelectorAll('[role="tab"]')[1]);
    await click(rowNamed(tree(el), "Risk"));
    const allow = [/topics\/\w+/g, /\b(Topics|Risk|Reporting|Fixed|Credit|Memo one|Memo two)\b/g];
    expect(findUntranslatedText(tree(el), { allow })).toEqual([]);
    const docList = tree(el).querySelector(".onto-tree-docs")!;
    const rows = docList.querySelectorAll("li");
    // remove (a refusal shown inline), then the reject form and the add picker
    await click(rows[0].querySelectorAll("button")[0]);
    expect(rows[0].querySelector(".onto-tree-refusal")).not.toBeNull();
    expect(findUntranslatedText(tree(el), { allow })).toEqual([]);
    await click(rows[1].querySelectorAll("button")[1]);
    await click(docList.querySelector('input[type="checkbox"]'));
    await click(docList.querySelectorAll(".onto-tree-actions button")[0]);
    expect(findUntranslatedText(tree(el), { allow })).toEqual([]);
  });
});
