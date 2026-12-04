// @vitest-environment happy-dom
// The document viewer in the pseudo-locale: the header, the outline, the page,
// the "more" menu, the delete confirmation, the annotation and history panels,
// and the chunk editor, history and colour dialogs. Text left in plain English
// skipped the catalog. The tree's pieces inside the viewer (the pane buttons,
// the type and status marks) are checked with it; the references panel's
// lists, another area's, are taken out first.
import type { ReactNode } from "react";
import { describe, expect, it, vi } from "vitest";
import { LoomcycleI18nProvider } from "@loomcycle/i18n";
import { findUntranslatedText } from "@loomcycle/i18n/testing";
import DocumentViewer from "./DocumentViewer";
import AnnotationPanel from "./components/AnnotationPanel";
import { CardBody } from "./components/AnnotationCard";
import ChunkEditorModal from "./components/ChunkEditorModal";
import DocUnavailable from "./components/DocUnavailable";
import MermaidDiagram from "./components/Mermaid";
import { ExplorerDataProvider, type ExplorerDataLayer } from "./lib/dataLayer";
import { DEFAULT_SCHEME } from "./lib/colorScheme";
import { annotationDraftProblem, writtenByLabel } from "./lib/annotation";
import uk from "./locales/uk";
import { FIXTURE_TEXT, ROOT_CHUNK, byText, click, pseudoProps, render, settle, stubDataLayer } from "./i18n/testkit";
import type { Annotation, ChunkDetail } from "./types";

// ---- Fixtures for the viewer only.
const SECTION = "s".repeat(32);
const annotation = (chunk_id: string, level: Annotation["level"]): Annotation => ({
  chunk_id,
  document_id: "arch",
  level,
  brief: "A short brief.",
  abstract: "A longer abstract.",
  language: "en",
  model: "model-x",
  manual: level === "branch",
  written_at: "2026-12-01T10:00:00Z",
  written_by: "run:abc",
  stale: true,
});
const revisions = [
  { revision: 1, created_at: 1_764_583_200_000_000_000, actor: "alice" },
  { revision: 2, created_at: 1_764_669_600_000_000_000, actor: "" },
];

// Text the viewer's fixtures supply, and identifiers it shows as data: the
// colour scheme's keys, a revision's actor, the annotation's language/model.
// The longer strings go first: the allow list strips in order.
const VIEWER_TEXT: ReadonlyArray<string | RegExp> = [
  "A short brief.", "A longer abstract.", "model-x", "alice", "Old body.", "Overview body.", "abc",
  ...Object.keys(DEFAULT_SCHEME).map((k) => k.replace(/^(doc|chunk)\./, "")),
  ...FIXTURE_TEXT,
  // A date the locale's formatter wrote (en-XA writes English month names).
  /[A-Z][a-z]{2} \d{1,2}, \d{4}, \d{1,2}:\d{2}\s?[AP]M/g,
  // @loomcycle/code-editor's own controls, translated by that package.
  "Unfold line",
  /-old\b|\+new\b|@@[^@]*@@/g,
  /\ben\b/g,
];

/** The stub data layer with the viewer's writes and reads added. */
function viewerLayer(): ExplorerDataLayer {
  const base = stubDataLayer();
  const mine: Record<string, unknown> = {
    documentGetChunk: vi.fn((id: string) =>
      Promise.resolve({
        id,
        document_id: "arch",
        parent_id: id === ROOT_CHUNK ? undefined : ROOT_CHUNK,
        position: 0,
        title: id === ROOT_CHUNK ? "Architecture" : "Overview",
        revision: 1,
        body: "Overview body.",
        fields: {},
      }),
    ),
    documentGetAnnotation: vi.fn((chunkId: string) =>
      Promise.resolve({ annotations: [annotation(chunkId, chunkId === ROOT_CHUNK ? "document" : "branch")] }),
    ),
    documentSetAnnotation: vi.fn().mockResolvedValue({}),
    documentHistory: vi.fn().mockResolvedValue({ revisions }),
    documentGetVersion: vi.fn().mockResolvedValue({ body: "Old body." }),
    documentDiff: vi.fn().mockResolvedValue({ diff: "@@ -1 +1 @@\n-old\n+new" }),
    documentCreateChunk: vi.fn().mockRejectedValue(new Error("not in this test")),
    documentSetAsset: vi.fn().mockRejectedValue(new Error("not in this test")),
    documentReorderChunk: vi.fn().mockResolvedValue({}),
    documentDeleteChunk: vi.fn().mockResolvedValue({}),
    documentUpdateChunk: vi.fn().mockResolvedValue({}),
    documentExportFile: vi.fn().mockResolvedValue({ blob: new Blob(["x"]), filename: "a.pdf" }),
  };
  return new Proxy(base, {
    get: (t, k) => (typeof k === "string" && k in mine ? mine[k] : t[k as keyof ExplorerDataLayer]),
  });
}

/** The viewer's own text in `root`: a copy without the other areas' pieces. */
function untranslated(root: Element): string[] {
  const copy = root.cloneNode(true) as Element;
  copy
    // The references panel's lists (CrossReferences, Connections) and the trail.
    .querySelectorAll(".doc-links-pane > :not(.doc-refs-empty), .doc-trail")
    .forEach((e) => e.remove());
  return findUntranslatedText(copy, { allow: VIEWER_TEXT });
}

function viewer(): ReactNode {
  return (
    <DocumentViewer
      dataLayer={viewerLayer()}
      documentId="arch"
      chunkId={SECTION}
      scope="tenant"
      canEditAnnotations
      onRegenerateAnnotation={() => undefined}
      {...pseudoProps()}
    />
  );
}

function inPseudo(node: ReactNode, layer: ExplorerDataLayer = viewerLayer()): ReactNode {
  const p = pseudoProps();
  return (
    <LoomcycleI18nProvider locale={p.locale!} catalogs={p.catalogs}>
      <ExplorerDataProvider value={layer}>{node}</ExplorerDataProvider>
    </LoomcycleI18nProvider>
  );
}

const rail = (el: Element, name: RegExp) =>
  [...el.querySelectorAll(".doc-rail-button")].find((b) => name.test(b.getAttribute("aria-label") ?? ""));

describe("document viewer in the pseudo-locale", () => {
  it("TestViewer_HeaderOutlineAndPage_LeaveNoEnglish", async () => {
    const el = await render(viewer());
    expect(el.querySelector(".doc-chunk")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
    // The references panel: its empty note is the viewer's.
    await click(el.querySelectorAll(".doc-rail-button")[1]);
    expect(el.querySelector(".doc-refs-empty")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
  });

  it("TestViewer_MoreMenuAndDeleteConfirm_LeaveNoEnglish", async () => {
    const el = await render(viewer());
    await click(el.querySelector(".doc-more-button"));
    expect(el.querySelector(".doc-more-list")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
    await click(el.querySelector('[data-key="chunk-delete"]'));
    expect(el.querySelector(".chunk-delete-confirm")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
  });

  it("TestViewer_AnnotationPanelAndEditor_LeaveNoEnglish", async () => {
    const el = await render(viewer());
    await click(rail(el, /annotation/i) ?? el.querySelectorAll(".doc-rail-button")[0]);
    expect(el.querySelector(".annotation-panel")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
    await click(el.querySelector(".annotation-actions button"));
    expect(el.querySelector(".annotation-editor")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
  });

  it("TestViewer_HistoryPanelAndModal_LeaveNoEnglish", async () => {
    const el = await render(viewer());
    const buttons = [...el.querySelectorAll(".doc-rail-button")];
    await click(buttons[buttons.length - 1]); // history is the last panel
    expect(el.querySelector(".doc-hist-revs")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
    await click(el.querySelector(".doc-hist-rev"));
    expect(untranslated(el)).toEqual([]);
    await click(el.querySelector(".doc-hist-diffbar button"));
    expect(el.querySelector(".doc-hist-diff")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
    // The chunk bar's history button opens the same view in a dialog.
    const sections = el.querySelectorAll(".doc-chunk");
    await click(sections[sections.length - 1].querySelectorAll(".doc-chunk-icon")[1]);
    expect(el.querySelector(".history-modal")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
  });

  it("TestViewer_ChunkEditorAndColours_LeaveNoEnglish", async () => {
    const el = await render(viewer());
    const sections = el.querySelectorAll(".doc-chunk");
    await click(sections[sections.length - 1].querySelector(".doc-chunk-edit"));
    expect(el.querySelector(".chunk-editor")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
    await click(byText(el, ".chunk-editor button", el.querySelector(".chunk-editor button")!.textContent!.trim()));
    await click(el.querySelector(".doc-more-button"));
    await click(el.querySelector('[data-key="colors"]'));
    expect(el.querySelector(".scheme-editor")).not.toBeNull();
    expect(untranslated(el)).toEqual([]);
  });

  it("TestViewer_EditorOfAMermaidAndAnImageChunk_LeavesNoEnglish", async () => {
    const chunk: ChunkDetail = {
      id: SECTION, document_id: "arch", position: 0, title: "Overview", revision: 1, type: "mermaid", body: "",
    };
    let el = await render(inPseudo(<ChunkEditorModal chunk={chunk} scope="tenant" onClose={() => {}} onSaved={() => {}} />));
    expect(findUntranslatedText(el, { allow: [...VIEWER_TEXT, "mermaid"] })).toEqual([]);
    el = await render(
      inPseudo(<ChunkEditorModal chunk={{ ...chunk, type: "image" }} scope="tenant" onClose={() => {}} onSaved={() => {}} />),
    );
    expect(findUntranslatedText(el, { allow: [...VIEWER_TEXT, "image"] })).toEqual([]);
  });

  it("TestAnnotationPanel_EmptyAndCard_LeaveNoEnglish", async () => {
    const el = await render(
      inPseudo(
        <>
          <AnnotationPanel records={[]} newLevel="document" onSave={async () => {}} onRegenerate={async () => {}} />
          <CardBody info={{ title: "", type: "Plan", status: "draft", stale: true }} loading />
          <DocUnavailable documentId="arch" scope="tenant" />
          <MermaidDiagram code="graph TD; A-->B" />
        </>,
      ),
    );
    expect(findUntranslatedText(el, { allow: VIEWER_TEXT })).toEqual([]);
    await settle();
    expect(findUntranslatedText(el, { allow: VIEWER_TEXT })).toEqual([]);
  });
});

describe("document viewer in Ukrainian", () => {
  it("TestViewer_Ukrainian_ShowsTheUkrainianText", async () => {
    const el = await render(
      <DocumentViewer dataLayer={viewerLayer()} documentId="arch" chunkId={SECTION} scope="tenant" locale="uk" catalogs={[uk]} />,
    );
    expect(el.querySelector(".doc-edit-label")?.textContent).toBe("редагувати");
    expect(el.querySelector(".doc-more-button")?.getAttribute("aria-label")).toBe("Дії з документом");
    await click(el.querySelector(".doc-more-button"));
    expect(el.querySelector('[data-key="download-pdf"]')?.textContent).toBe("завантажити PDF");
  });

  it("TestAnnotationHelpers_EnglishWrappersKeepTheirText", () => {
    expect(annotationDraftProblem("x".repeat(241), "a")).toBe("The brief is longer than 240 characters.");
    expect(annotationDraftProblem("b", "x".repeat(2001))).toBe("The abstract is longer than 2000 characters.");
    expect(writtenByLabel("run:abc")).toBe("run abc");
  });
});
