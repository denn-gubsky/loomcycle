// @vitest-environment happy-dom
import { act, type ReactNode } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter, Outlet, Route, Routes } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { LoomcycleI18nProvider, pseudoBundle, PSEUDO_LOCALE, type CatalogBundle } from "@loomcycle/i18n";
import { findUntranslatedText } from "@loomcycle/i18n/testing";
import { NAMESPACE, en } from "../i18n/en";
import type { Principal } from "../api";
import type { TaxonomyStudioMapProps } from "../components/TaxonomyStudioMap";
import TaxonomyStudio from "./TaxonomyStudio";

// The taxonomy studio page (RFC HU P6) against a stubbed /v1/_ontology,
// /v1/_path, /v1/_library/agents and /v1/_document: the draft's tree read from
// export_md + query_chunks + the side table, each edit's cluster_edit body, the
// lasso reaching the assistant's context, and the page with no draft.

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

// The map is three.js; the test keeps the props the page hands it.
const map = vi.hoisted(() => ({ props: null as TaxonomyStudioMapProps | null }));
vi.mock("../components/TaxonomyStudioMap", () => ({
  default: (p: TaxonomyStudioMapProps) => {
    map.props = p;
    return <div className="map-stub" />;
  },
}));

// The assistant's run: the test reads what it would start.
const run = vi.hoisted(() => ({ start: vi.fn(), send: vi.fn() }));
vi.mock("../hooks/useRunStream", () => ({
  useRunStream: () => ({
    events: [],
    status: "idle",
    agentId: "",
    sessionId: "",
    runId: "",
    error: null,
    pendingInterrupt: null,
    answerInterrupt: () => {},
    awaitingInput: false,
    lastUsage: null,
    start: run.start,
    startDraft: () => {},
    attach: () => {},
    sendMessage: () => {},
    send: run.send,
    cancel: () => {},
    compact: () => {},
    reset: () => {},
  }),
}));
vi.mock("../components/LiveRunPane", () => ({ default: () => <div className="live-run-stub" /> }));

const DRAFT = "/taxonomies/.drafts/stance-1";

const meta = (id: string, fields: Record<string, unknown>) => `<!-- loom: ${JSON.stringify({ id, fields })} -->`;
const markdown = [
  "# stance-1",
  meta("r0", { lens: "stance", lens_version: 2, overall: { silhouette: 0.41, coverage: 0.8, found: [3, 2], kept: [2, 1] } }),
  "",
  "## Supply risk",
  meta("c1", {
    key: "1",
    level: 1,
    size: 4,
    stability: 0.91,
    terms: ["supplier", "delay"],
    overlap: [{ scheme: "topics", concepts: [{ name: "Risk", share: 0.75 }], unplaced: 0.25 }],
    loose: 1,
  }),
  "",
  "Exemplars, nearest the centre first:",
  "",
  "- [Report A](loom:doc/dA?scope=tenant) (0.912): a brief",
  "",
  "### Late parts",
  meta("c3", { key: "1.1", level: 2, size: 3, stability: 0.8, terms: [], loose: 0 }),
  "",
  "## Pricing",
  meta("c2", { key: "2", level: 1, size: 2, stability: 0.7, terms: ["price"], loose: 0 }),
  "",
  "## (loose)",
  meta("l0", { size: 5 }),
  "",
  "5 documents here are in no stable cluster.",
  "",
].join("\n");

const chunks = [
  { id: "r0", document_id: "d0", position: 0, title: "stance-1", revision: 1 },
  { id: "c1", document_id: "d0", parent_id: "r0", position: 0, title: "Supply risk", revision: 1 },
  { id: "c3", document_id: "d0", parent_id: "c1", position: 0, title: "Late parts", revision: 1 },
  { id: "c2", document_id: "d0", parent_id: "r0", position: 1, title: "Pricing", revision: 1 },
  { id: "l0", document_id: "d0", parent_id: "r0", position: 2, title: "(loose)", revision: 1 },
];

const memberRows = [
  ["c1", '["dA","dB","dC","dD"]'],
  ["c3", '[{"id":"dA","margin":0.1},{"id":"dB"},{"id":"dC"}]'],
  ["c2", '["dE","dF"]'],
];

type Call = { url: string; body?: Record<string, unknown> };

const ok = (v: unknown) => new Response(JSON.stringify(v), { status: 200 });

function stubServer(calls: Call[], opts: { drafts?: string[]; agent?: boolean; editError?: string } = {}) {
  const drafts = opts.drafts ?? [DRAFT];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const body = init?.body ? (JSON.parse(String(init.body)) as Record<string, unknown>) : undefined;
      calls.push({ url, body });
      if (url.startsWith("/v1/_ontology")) {
        return ok({ tenant: "t", confirmed: true, lenses: [{ name: "stance", in_force: true }, { name: "old", in_force: false }] });
      }
      if (url.startsWith("/v1/_library/agents")) {
        return ok({ entries: opts.agent === false ? [] : [{ name: "kb/taxonomy-studio", in_static: true }] });
      }
      if (url.startsWith("/v1/_path")) {
        return ok({ path: "/taxonomies/.drafts", entries: drafts.map((p) => ({ name: p.split("/").pop(), kind: "document", full_path: p })) });
      }
      if (url.startsWith("/v1/_document")) {
        switch (body?.op) {
          case "export_md":
            return ok({ markdown, document_id: "d0", title: "stance-1" });
          case "query_chunks":
            return body.sql ? ok({ columns: ["chunk_id", "members"], rows: memberRows }) : ok({ chunks });
          case "documents_summary":
            return ok({ documents: (body.document_ids as string[]).map((id) => ({ document_id: id, title: `Title ${id}` })) });
          case "cluster_edit":
            if (opts.editError) return new Response(JSON.stringify({ error: opts.editError }), { status: 422 });
            return ok({ draft: DRAFT, document_id: "d0", action: body.action, clusters: [] });
          case "cluster":
            return ok({ lens: body.lens, vectors: true, overall: { silhouette: 0.5, coverage: 0.9, found: [4], kept: [3] }, draft: { path: DRAFT, document_id: "d0" } });
        }
      }
      return new Response("404 page not found", { status: 404 });
    }),
  );
}

const operator = { tenant_id: "t", subject: "ops", scopes: ["substrate:tenant"], is_admin: false, legacy: false } as Principal;

let root: Root | undefined;
let host: HTMLElement | undefined;
beforeEach(() => {
  map.props = null;
  run.start.mockClear();
  run.send.mockClear();
});
afterEach(() => {
  act(() => root?.unmount());
  host?.remove();
  root = undefined;
  host = undefined;
  vi.unstubAllGlobals();
});

async function settle() {
  for (let i = 0; i < 8; i++) await act(async () => new Promise((r) => setTimeout(r, 0)));
}

async function mount(entry: string, wrap: (n: ReactNode) => ReactNode = (n) => n): Promise<HTMLElement> {
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  await act(async () =>
    root!.render(
      wrap(
        <MemoryRouter initialEntries={[entry]}>
          <Routes>
            <Route element={<Outlet context={{ principal: operator, userId: "" }} />}>
              <Route path="/taxonomy-studio" element={<TaxonomyStudio />} />
            </Route>
          </Routes>
        </MemoryRouter>,
      ),
    ),
  );
  await settle();
  return host;
}

const withDraft = "/taxonomy-studio?draft=" + encodeURIComponent(DRAFT);

const node = (el: HTMLElement, id: string) => el.querySelector<HTMLElement>(`[data-cluster="${id}"]`)!;
const rowOf = (el: HTMLElement, id: string) => node(el, id).querySelector<HTMLElement>(":scope > .taxonomy-studio-row")!;
const actionsOf = (el: HTMLElement, id: string) => node(el, id).querySelector<HTMLElement>(":scope > .taxonomy-studio-actions")!;
const buttonIn = (scope: Element, label: string) =>
  Array.from(scope.querySelectorAll("button")).find((b) => b.textContent === label) as HTMLButtonElement;
const editBodies = (calls: Call[]) => calls.filter((c) => c.body?.op === "cluster_edit").map((c) => c.body);

function setInput(input: HTMLInputElement | HTMLTextAreaElement, v: string) {
  const proto = input instanceof HTMLTextAreaElement ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
  Object.getOwnPropertyDescriptor(proto, "value")!.set!.call(input, v);
  input.dispatchEvent(new Event("input", { bubbles: true }));
}

function setSelect(select: HTMLSelectElement, v: string) {
  select.value = v;
  select.dispatchEvent(new Event("change", { bubbles: true }));
}

describe("TaxonomyStudio", () => {
  it("TestTaxonomyStudio_RendersTheDraftTreeFromTheDocumentAPI", async () => {
    const calls: Call[] = [];
    stubServer(calls);
    const el = await mount(withDraft);
    const names = Array.from(el.querySelectorAll(".taxonomy-studio-name")).map((n) => n.textContent);
    expect(names).toEqual(["Supply risk", "Late parts", "Pricing"]);
    // Late parts is nested under Supply risk; the (loose) chunk is no cluster.
    expect(node(el, "c1").querySelector('[data-cluster="c3"]')).toBeTruthy();
    expect(el.querySelector('[data-cluster="l0"]')).toBeNull();
    expect(rowOf(el, "c1").textContent).toContain("size 4");
    expect(rowOf(el, "c1").textContent).toContain("stability 0.91");
    expect(rowOf(el, "c1").textContent).toContain("75% under Risk (topics)");
    expect(node(el, "c1").textContent).toContain("terms: supplier, delay");
    // The draft's own figures, and where its proposal will wait.
    expect(el.textContent).toContain("Silhouette 0.41 · coverage 80% · found 3 / 2 · kept 2 / 1");
    expect(el.querySelector('a[href="/ontology"]')).toBeTruthy();
    // The member list is read for this draft only, from the side table.
    const sql = calls.find((c) => c.body?.sql)?.body?.sql as string;
    expect(sql).toContain("taxonomy_draft_clusters");
    expect(sql).toContain("document_id = 'd0'");

    // Expanding a cluster lists its member documents by title.
    await act(async () => rowOf(el, "c2").querySelector<HTMLButtonElement>(".taxonomy-studio-toggle")!.click());
    await settle();
    const members = Array.from(node(el, "c2").querySelectorAll(".taxonomy-studio-members li")).map((l) => l.textContent);
    expect(members).toEqual(["Title dE", "Title dF"]);
  });

  it("TestTaxonomyStudio_ColoursTheMapByClusterAtTheChosenLevel", async () => {
    stubServer([]);
    const el = await mount(withDraft);
    expect(map.props?.lens).toBe("stance");
    expect(map.props?.colourBy).toEqual({ dA: "1", dB: "1", dC: "1", dD: "1", dE: "2", dF: "2" });
    const level = el.querySelector<HTMLSelectElement>(".taxonomy-studio-level select")!;
    await act(async () => setSelect(level, "2"));
    await settle();
    expect(map.props?.colourBy).toEqual({ dA: "1.1", dB: "1.1", dC: "1.1" });
  });

  it("TestTaxonomyStudio_RenameSendsClusterEditRenameAndReloads", async () => {
    const calls: Call[] = [];
    stubServer(calls);
    const el = await mount(withDraft);
    const exportsBefore = calls.filter((c) => c.body?.op === "export_md").length;
    await act(async () => buttonIn(actionsOf(el, "c2"), "Rename").click());
    const input = rowOf(el, "c2").querySelector<HTMLInputElement>(".taxonomy-studio-rename input")!;
    await act(async () => setInput(input, "Price pressure"));
    await act(async () => buttonIn(rowOf(el, "c2"), "Save").click());
    await settle();
    expect(editBodies(calls)).toEqual([{ op: "cluster_edit", scope: "tenant", draft: DRAFT, action: "rename", id: "c2", name: "Price pressure" }]);
    expect(calls.filter((c) => c.body?.op === "export_md").length).toBe(exportsBefore + 1);
  });

  it("TestTaxonomyStudio_MergeSendsTheSelectedSiblingsIntoTheTarget", async () => {
    const calls: Call[] = [];
    stubServer(calls);
    const el = await mount(withDraft);
    expect(buttonIn(el.querySelector(".taxonomy-studio-merge")!, "Merge")).toBeUndefined();
    for (const id of ["c1", "c2"]) {
      await act(async () => rowOf(el, id).querySelector<HTMLInputElement>('input[type="checkbox"]')!.click());
    }
    const merge = el.querySelector<HTMLElement>(".taxonomy-studio-merge")!;
    await act(async () => setSelect(merge.querySelector("select")!, "c2"));
    await act(async () => buttonIn(merge, "Merge").click());
    await settle();
    expect(editBodies(calls)).toEqual([{ op: "cluster_edit", scope: "tenant", draft: DRAFT, action: "merge", into_id: "c2", from_ids: ["c1"] }]);
  });

  it("TestTaxonomyStudio_MoveByMenuAndByDropSendClusterEditMove", async () => {
    const calls: Call[] = [];
    stubServer(calls);
    const el = await mount(withDraft);
    // The menu offers neither the cluster itself nor its own subtree.
    const menu = actionsOf(el, "c1").querySelector("select")!;
    expect(Array.from(menu.options).map((o) => o.value)).toEqual(["", "c2"]);
    await act(async () => setSelect(actionsOf(el, "c3").querySelector("select")!, "__top__"));
    await settle();
    // A drop of Pricing onto Supply risk puts it under Supply risk.
    const data = new Map<string, string>();
    const dt = { setData: (k: string, v: string) => data.set(k, v), getData: (k: string) => data.get(k) ?? "" };
    const drag = (type: string, target: HTMLElement) => {
      const ev = new Event(type, { bubbles: true, cancelable: true });
      Object.defineProperty(ev, "dataTransfer", { value: dt });
      target.dispatchEvent(ev);
    };
    await act(async () => drag("dragstart", rowOf(el, "c2")));
    await act(async () => drag("drop", rowOf(el, "c1")));
    await settle();
    expect(editBodies(calls)).toEqual([
      { op: "cluster_edit", scope: "tenant", draft: DRAFT, action: "move", id: "c3", new_parent_id: "" },
      { op: "cluster_edit", scope: "tenant", draft: DRAFT, action: "move", id: "c2", new_parent_id: "c1" },
    ]);
  });

  it("TestTaxonomyStudio_SplitSendsKAndShowsARefusal", async () => {
    const calls: Call[] = [];
    stubServer(calls, { editError: "cluster_edit: lens_unavailable: stance (the basis was refitted); nothing was changed" });
    const el = await mount(withDraft);
    const k = actionsOf(el, "c1").querySelector<HTMLInputElement>('input[type="number"]')!;
    await act(async () => setInput(k, "3"));
    await act(async () => buttonIn(actionsOf(el, "c1"), "Split").click());
    await settle();
    expect(editBodies(calls)).toEqual([{ op: "cluster_edit", scope: "tenant", draft: DRAFT, action: "split", id: "c1", k: [3] }]);
    expect(el.querySelector('[role="alert"]')?.textContent).toContain("lens_unavailable");
  });

  it("TestTaxonomyStudio_LassoSelectionReachesTheAssistantContext", async () => {
    stubServer([]);
    const el = await mount(withDraft);
    await act(async () => map.props!.onLasso(["dE", "dF"]));
    await act(async () => rowOf(el, "c1").querySelector<HTMLInputElement>('input[type="checkbox"]')!.click());
    expect(el.textContent).toContain("Selected — documents: 2, clusters: 1");
    const box = el.querySelector<HTMLTextAreaElement>(".taxonomy-studio-assistant textarea")!;
    await act(async () => setInput(box, "name these"));
    await act(async () => buttonIn(el.querySelector(".taxonomy-studio-assistant")!, "send").click());
    expect(run.start).toHaveBeenCalledTimes(1);
    const req = run.start.mock.calls[0][0];
    expect(req.agent).toBe("kb/taxonomy-studio");
    expect(req.interactive).toBe(true);
    expect(req.metadata).toEqual({ draft: DRAFT, lens: "stance" });
    expect(req.prompt).toContain(`draft=${DRAFT} document_id=d0 lens=stance`);
    expect(req.prompt).toContain("- [c1] 1 · Supply risk · 4 · 1");
    expect(req.prompt).toContain("  - [c3] 1.1 · Late parts · 3 · 2");
    expect(req.prompt).toContain("selected clusters: c1");
    expect(req.prompt).toContain("selected documents: dE, dF");
    expect(req.prompt.endsWith("[/context]\n\nname these")).toBe(true);
  });

  it("TestTaxonomyStudio_ClusterButtonRunsClusterAndOpensTheDraft", async () => {
    const calls: Call[] = [];
    stubServer(calls, { drafts: [] });
    const el = await mount("/taxonomy-studio");
    expect(el.textContent).toContain("No draft is open.");
    const lens = el.querySelector<HTMLSelectElement>(".taxonomy-studio-toolbar select")!;
    expect(Array.from(lens.options).map((o) => o.value)).toEqual(["stance", "raw"]);
    await act(async () => buttonIn(el.querySelector(".taxonomy-studio-toolbar")!, "Cluster").click());
    await settle();
    expect(calls.find((c) => c.body?.op === "cluster")?.body).toEqual({ op: "cluster", scope: "tenant", lens: "stance" });
    expect(el.textContent).toContain(`Draft written: ${DRAFT}`);
    expect(el.textContent).toContain("Silhouette 0.5 · coverage 90% · found 4 · kept 3");
    expect(el.querySelectorAll(".taxonomy-studio-name").length).toBe(3);
  });

  it("TestTaxonomyStudio_RendersWithoutADraftOrTheStudioAgent", async () => {
    stubServer([], { drafts: [], agent: false });
    const el = await mount("/taxonomy-studio");
    expect(el.textContent).toContain("No draft is open.");
    expect(map.props).toBeNull();
    expect(el.querySelector(".doc-assistant-hint")?.textContent).toContain("kb/taxonomy-studio");
  });

  it("TestTaxonomyStudio_HasNoUntranslatedText", async () => {
    stubServer([]);
    const pseudo: CatalogBundle = pseudoBundle(NAMESPACE, en);
    const el = await mount(withDraft, (n) => (
      <LoomcycleI18nProvider locale={PSEUDO_LOCALE} catalogs={[pseudo]}>
        {n}
      </LoomcycleI18nProvider>
    ));
    await act(async () => rowOf(el, "c1").querySelector<HTMLButtonElement>(".taxonomy-studio-toggle")!.click());
    await settle();
    // Cluster names, terms, lens and draft names are data.
    const data = ["Supply risk", "Late parts", "Pricing", "supplier", "delay", "price", "Risk", "topics", "stance", "raw", "stance-1", /Title d[A-D]/];
    expect(findUntranslatedText(el, { allow: data })).toEqual([]);
  });
});
