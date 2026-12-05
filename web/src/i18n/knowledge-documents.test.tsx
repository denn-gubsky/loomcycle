// @vitest-environment happy-dom
import { act, type ReactNode } from "react";
import { type Root, createRoot } from "react-dom/client";
import { MemoryRouter, Outlet, Route, Routes } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { LoomcycleI18nProvider, pseudoBundle, PSEUDO_LOCALE } from "@loomcycle/i18n";
import { findUntranslatedText } from "@loomcycle/i18n/testing";
import { NAMESPACE, en } from "./en";
import uk from "./locales/uk";
import VolumesView from "../pages/VolumesView";
import DocumentsView from "../pages/DocumentsView";
import VolumeEditModal from "../components/VolumeEditModal";
import MemoryEntryEditModal from "../components/MemoryEntryEditModal";
import DocumentAssistantPanel from "../components/DocumentAssistantPanel";
import DocumentChunkTree, { buildChunkTree } from "../components/DocumentChunkTree";
import SubjectMergePanel, { mergeSummary } from "../components/SubjectMergePanel";
import { SubjectPrincipalControl } from "../components/SubjectPrincipalPanel";
import type { ChunkRow, MergeSubjectsResult } from "../api";

// The knowledge area's document, path, memory and volume pages (RFC HQ P8c) in
// the pseudo-locale: every catalog string comes out accented, so a plain English
// word left on the page is a literal nobody extracted.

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

async function render(node: ReactNode): Promise<HTMLElement> {
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  await act(async () => root!.render(node));
  await settle();
  return host;
}

// The pages read the signed-in principal from the Layout's outlet context.
const layout = { userId: "", runsUserId: "", principal: null, focusTenant: "" };
const routed = (node: ReactNode) => (
  <MemoryRouter>
    <Routes>
      <Route element={<Outlet context={layout} />}>
        <Route path="*" element={node} />
      </Route>
    </Routes>
  </MemoryRouter>
);

const pseudo = (node: ReactNode) => (
  <LoomcycleI18nProvider locale={PSEUDO_LOCALE} catalogs={[pseudoBundle(NAMESPACE, en)]}>
    {routed(node)}
  </LoomcycleI18nProvider>
);

const json = (v: unknown) => new Response(JSON.stringify(v), { status: 200 });

function stubVolumes() {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === "/v1/_volumes")
        return json({
          entries: [
            { name: "shared", source: "static", path: "/srv/shared", mode: "ro", default: true, dynamic_root: false },
            { name: "pool", source: "static", path: "/srv/pool", mode: "rw", default: false, dynamic_root: true },
            {
              name: "repo-a",
              source: "dynamic",
              path: "/srv/pool/acme/repo-a",
              mode: "rw",
              default: false,
              dynamic_root: false,
              created_at: "2026-12-01T10:00:00Z",
            },
          ],
        });
      if (url === "/v1/_volumes/ephemeral")
        return json({ entries: [{ name: "scratch", root_run_id: "run_0123456789abcdef", path: "/tmp/x", mode: "rw", created_at: "2026-12-01T10:00:00Z" }] });
      if (url === "/v1/_library/agents")
        return json({ entries: [{ name: "coder", in_static: true, in_substrate: false, static_definition: { volumes: ["repo-a", "shared"] } }] });
      return new Response("{}", { status: 404 });
    }),
  );
}

// The shared console parts (TreeItem, DetailHeader, CollapseButton, PaneRail)
// write their own fold labels and the "Collapse the …" / "Show the …" around the
// label the page passes; they are the shell's, not this area's, and are
// translated with it.
const CONSOLE_PARTS = [/Collapse the /, /Show the /, /^(collapse|expand|Breadcrumb)$/];
// Data the stubs return: paths first (they contain the names), volume and agent
// names, the run id, and the rw / ro mode, a wire value shown as it is.
const VOLUME_DATA = [
  "/srv/pool/acme/repo-a",
  "/srv/shared",
  "/srv/pool",
  "/tmp/x",
  "repo-a",
  "shared",
  "pool",
  "scratch",
  "coder",
  /run_[0-9a-f]+/,
  /^(rw|ro)$/,
];

function click(el: Element | null | undefined) {
  expect(el).toBeTruthy();
  act(() => (el as HTMLElement).click());
}

describe("knowledge area (documents, volumes, memory) in the pseudo-locale", () => {
  it("TestKnowledgeDocuments_VolumesPageHasNoUntranslatedText", async () => {
    stubVolumes();
    const el = await render(pseudo(<VolumesView />));
    expect(findUntranslatedText(el, { allow: [...CONSOLE_PARTS, ...VOLUME_DATA] })).toEqual([]);

    // The dynamic volume's detail, with its Delete and Purge, then the purge dialog.
    const row = Array.from(el.querySelectorAll('[aria-level="2"] > .etree-row')).find((n) => n.textContent?.includes("repo-a"));
    click(row);
    await settle();
    expect(el.textContent).toContain("/srv/pool/acme/repo-a");
    expect(findUntranslatedText(el, { allow: [...CONSOLE_PARTS, ...VOLUME_DATA] })).toEqual([]);
    const purge = el.querySelector("button.danger");
    click(purge);
    await settle();
    expect(el.querySelector(".modal")).toBeTruthy();
    expect(findUntranslatedText(el, { allow: [...CONSOLE_PARTS, ...VOLUME_DATA] })).toEqual([]);
  });

  it("TestKnowledgeDocuments_ModalsHaveNoUntranslatedText", async () => {
    // rw / ro and agent / user are wire values the selects show as they are.
    const allow = [/\brw\b/, /\bro\b/, "Write/Edit", "repo-a", "company-policy", /\bagent\b/, /\buser\b/, "researcher-agent", "alice", '{"format": "json"}', "TTL", "JSON", "ID"];
    let el = await render(pseudo(<VolumeEditModal existingNames={["taken"]} onClose={() => {}} onSaved={() => {}} />));
    expect(findUntranslatedText(el, { allow })).toEqual([]);
    act(() => root?.unmount());
    host?.remove();
    el = await render(pseudo(<MemoryEntryEditModal mode="create" scope="user" scopeID="alice" onClose={() => {}} onSaved={() => {}} />));
    expect(findUntranslatedText(el, { allow })).toEqual([]);
  });

  it("TestKnowledgeDocuments_AssistantAndChunkTreeHaveNoUntranslatedText", async () => {
    // The assistant's agent is not registered: it shows the hint naming it.
    vi.stubGlobal("fetch", vi.fn(async () => json({ entries: [] })));
    const chunks: ChunkRow[] = [
      { id: "c1", title: "Root", position: 0 } as ChunkRow,
      { id: "c2", parent_id: "c1", title: "", position: 0 } as ChunkRow,
    ];
    const el = await render(
      pseudo(
        <>
          <DocumentAssistantPanel documentId="d1" scope="user" chunks={[]} selectedChunk={null} onChanged={() => {}} onStopped={() => {}} />
          <DocumentChunkTree tree={buildChunkTree(chunks)} onSelect={() => {}} />
          <DocumentChunkTree tree={[]} onSelect={() => {}} />
        </>,
      ),
    );
    // README is a file name; "Root" is the stub chunk's title.
    expect(findUntranslatedText(el, { allow: ["README", "Root"] })).toEqual([]);
  });

  it("TestKnowledgeDocuments_SubjectPanelsAndDocumentPageHaveNoUntranslatedText", async () => {
    const el = await render(
      pseudo(
        <>
          <DocumentsView />
          <SubjectMergePanel documentId="d1" />
          <SubjectPrincipalControl principal="" busy={false} onBind={() => {}} onClear={() => {}} />
          <SubjectPrincipalControl principal="u-ada" busy={false} onBind={() => {}} onClear={() => {}} />
        </>,
      ),
    );
    // The examples in the placeholders are identifiers; URL and ID are kept in English.
    expect(findUntranslatedText(el, { allow: ["person:ada-lovelace", "u-ada", "URL", "ID"] })).toEqual([]);
  });
});

describe("knowledge area (documents, volumes) in Ukrainian", () => {
  it("TestKnowledgeDocuments_VolumesPageRendersUkrainian", async () => {
    stubVolumes();
    const el = await render(
      <LoomcycleI18nProvider locale="uk" catalogs={[uk]}>
        {routed(<VolumesView />)}
      </LoomcycleI18nProvider>,
    );
    expect(el.querySelector("h2")?.textContent).toBe("Томи");
    expect(el.textContent).toContain("4 томи");
  });

  it("TestKnowledgeDocuments_MergeSummaryAgreesWithTheNumber", () => {
    const r = {
      duplicate: { natural_key: "person:a" },
      survivor: { natural_key: "person:b" },
      facts_moved: 1,
      statements_repointed: 5,
      statements_retired: 0,
      statements_left: 0,
    } as unknown as MergeSubjectsResult;
    // Without a translator the English the tests have always read.
    expect(mergeSummary(r)).toBe("Merged person:a into person:b, 1 fact moved, 5 statements re-pointed.");
  });
});
