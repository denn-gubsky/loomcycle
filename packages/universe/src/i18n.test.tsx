// @vitest-environment happy-dom
// The star map's text in the pseudo-locale: the toolbar and its status line,
// the notices, the legend, the hover tooltip, the links panel and the new-link
// dialog, the saved-views menu and the search panel. Text left in plain English
// skipped the catalog. WebGL does not run under happy-dom, so the scene is a
// stand-in that records what the navigator tells it (its own words included)
// and lets the test hover and pick stars.
import { act, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { pseudoBundle } from "@loomcycle/i18n";
import { findUntranslatedText } from "@loomcycle/i18n/testing";
import UniverseNavigator from "./components/UniverseNavigator";
import UniverseView from "./components/UniverseView";
import { linkRows } from "./components/Links";
import { addPage, emptyModel } from "./lib/model";
import uk from "./locales/uk";
import ru from "./locales/ru";
import { NAMESPACE, en } from "./i18n/en";
import { messages as ukMessages } from "./i18n/uk";
import type { UniverseDataLayer } from "./lib/dataLayer";
import type { SavedUniverseView } from "./lib/views";
import type { GraphSnapshot } from "./types";
import type { SceneCallbacks, SceneText } from "./render/scene";

// ---- the scene stand-in
const scene = vi.hoisted(() => ({
  fail: false,
  cb: undefined as SceneCallbacks | undefined,
  text: undefined as SceneText | undefined,
}));

vi.mock("./render/scene", () => ({
  UniverseScene: class {
    constructor(_el: HTMLElement, cb: SceneCallbacks) {
      if (scene.fail) throw new Error("gl-off");
      scene.cb = cb;
    }
    setText(t: SceneText) {
      scene.text = t;
    }
    refreshTheme() {}
    dispose() {}
    setAnimate() {}
    setData() {}
    setMode() {}
    setMarker() {}
    setSelection() {}
    setHits() {}
    flyTo() {}
    isInView() {
      return true;
    }
    home() {}
    frame() {}
    getCamera() {
      return undefined;
    }
    setCamera() {}
  },
}));

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let root: Root | undefined;
let host: HTMLElement | undefined;
beforeEach(() => {
  scene.fail = false;
  scene.cb = undefined;
  scene.text = undefined;
});
afterEach(() => {
  act(() => root?.unmount());
  host?.remove();
  root = undefined;
  host = undefined;
});

async function settle(): Promise<void> {
  for (let i = 0; i < 5; i++) {
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
  }
}

async function render(node: ReactNode): Promise<HTMLElement> {
  host = document.createElement("div");
  document.body.appendChild(host);
  root = createRoot(host);
  await act(async () => {
    root!.render(node);
  });
  await settle();
  return host;
}

async function click(el: Element | null | undefined): Promise<void> {
  if (!el) throw new Error("click: no element");
  await act(async () => {
    (el as HTMLElement).click();
  });
  await settle();
}

async function typeInto(input: HTMLInputElement, v: string): Promise<void> {
  await act(async () => {
    const set = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!;
    set.call(input, v);
    input.dispatchEvent(new Event("input", { bubbles: true }));
  });
  await new Promise((r) => setTimeout(r, 150)); // names search debounces 120 ms
  await settle();
}

// ---- a fixed sky: documents A (A0 root, A1), B (B0, B1), C (C0) under /kb
const DOCS = { A: ["A0", "A1"], B: ["B0", "B1"], C: ["C0"] } as const;
type DocName = keyof typeof DOCS;
const LONG_AGO = 1e15; // ns; an edge invalid since then has expired

function snapshot(docs: DocName[] = ["A", "B", "C"]): GraphSnapshot {
  const ids: string[] = [];
  const docIdx: number[] = [];
  const parent: number[] = [];
  docs.forEach((d, di) => {
    const base = ids.length;
    DOCS[d].forEach((c, i) => {
      ids.push(c);
      docIdx.push(di);
      parent.push(i === 0 ? -1 : base);
    });
  });
  const at = (c: string) => ids.indexOf(c);
  return {
    page: { documents: docs.length },
    codes: { types: ["Plan", "Rfc"], statuses: ["draft", "done"], kinds: ["related", "supports"] },
    documents: {
      ids: [...docs],
      titles: docs.map((d) => `Doc ${d}`),
      root_chunk_ids: docs.map((d) => DOCS[d][0]),
      type_code: docs.map((_, i) => i % 2),
      status_code: docs.map((_, i) => i % 2),
      paths: docs.map((d) => [`/kb/${d}`]),
    },
    chunks: {
      ids,
      document_idx: docIdx,
      parent_idx: parent,
      type_code: ids.map(() => -1),
      status_code: ids.map(() => -1),
      titles: ids.map((c) => `Chunk ${c}`),
    },
    edges: {
      ids: ["e1", "e2", "e3"],
      from_idx: [at("A1"), at("A0"), at("A0")],
      to_idx: [at("B1"), at("C0"), at("B0")],
      kind_code: [0, 1, 0],
      status_code: [1, 0, 1],
      confidence: [0.8, null, null],
      invalid_at: [null, null, LONG_AGO],
      truncated: true,
    },
    projection: { model: "m", basis_version: 1, xyz: ids.flatMap((_, i) => [i, i * 2, i * 3]), missing: [] },
  };
}
// edges' status codes index codes.statuses for documents too; give edges their own
function sky(): GraphSnapshot {
  const s = snapshot();
  s.codes.statuses = ["proposed", "asserted", "draft", "done"];
  s.documents!.status_code = [2, 3, 2];
  return s;
}

const VIEW: SavedUniverseView = {
  documentId: "v1",
  title: "My view",
  state: { mode: "meaning", planar: false, depth: 1, focus: true, hiddenKinds: [], type: "Plan" },
} as unknown as SavedUniverseView;

function data(over: Partial<UniverseDataLayer> = {}): UniverseDataLayer {
  return {
    graphSnapshot: vi.fn().mockResolvedValue(sky()),
    search: vi.fn().mockResolvedValue({ hits: [] }),
    memorySearch: vi.fn().mockResolvedValue([]),
    writeLink: vi.fn().mockResolvedValue({}),
    reviewLink: vi.fn().mockResolvedValue({}),
    listViews: vi.fn().mockResolvedValue([VIEW]),
    getView: vi.fn().mockResolvedValue(null),
    saveView: vi.fn().mockResolvedValue(VIEW),
    deleteView: vi.fn().mockResolvedValue(undefined),
    ...over,
  } as UniverseDataLayer;
}

// Text the fixture itself supplies, which no catalog translates.
const ALLOW: ReadonlyArray<string | RegExp> = [
  /Doc [ABCZ]/,
  "Z9",
  // The projection route, passed into the message as is.
  "POST /v1/_document/project",
  /Chunk [ABC]\d/,
  "related",
  "supports",
  "Plan",
  "Rfc",
  "draft",
  "done",
  "My view",
  "gl-off",
  "boom",
  "Esc",
  "kb",
];

const pseudo = { locale: "en-XA", catalogs: [pseudoBundle(NAMESPACE, en)] };
const untranslated = (el: Element = document.body) => findUntranslatedText(el, { allow: ALLOW });
const buttonTitled = (el: Element, re: RegExp) =>
  [...el.querySelectorAll("button")].find((b) => re.test(b.getAttribute("title") ?? ""));

async function mountPseudo(over: Partial<UniverseDataLayer> = {}) {
  return render(
    <UniverseNavigator
      {...pseudo}
      dataLayer={data(over)}
      scope="user"
      subject="ana"
      selection={{ documentId: "A" }}
      onToggleMaximize={() => {}}
    />,
  );
}

describe("the root's language", () => {
  it("TestUniverseNavigator_CarriesLangOnlyWhenGivenALocale", async () => {
    const el = await render(<UniverseNavigator dataLayer={data()} scope="user" locale="uk" catalogs={[uk]} />);
    expect(el.querySelector(".loomcycle-universe")?.getAttribute("lang")).toBe("uk");
    act(() => root?.unmount());
    const plain = await render(<UniverseNavigator dataLayer={data()} scope="user" />);
    expect(plain.querySelector(".loomcycle-universe")?.hasAttribute("lang")).toBe(false);
  });

  it("TestUniverseView_CarriesLangOnTheRootOnly", async () => {
    const el = await render(<UniverseView dataLayer={data()} scope="user" locale="ru" catalogs={[ru]} />);
    expect(el.querySelector(".loomcycle-universe-root")?.getAttribute("lang")).toBe("ru");
    expect(el.querySelector(".loomcycle-universe")?.hasAttribute("lang")).toBe(false);
    expect(el.textContent).toContain("структура");
    act(() => root?.unmount());
    const plain = await render(<UniverseView dataLayer={data()} scope="user" />);
    expect(plain.querySelector(".loomcycle-universe-root")?.hasAttribute("lang")).toBe(false);
  });
});

describe("pseudo-locale: nothing skips the catalog", () => {
  it("TestPseudo_ToolbarLegendLinksAndSearch", async () => {
    const el = await mountPseudo();
    // The host selected document A: its links are listed and drawn.
    expect(el.querySelector(".lu-legend")).not.toBeNull();
    expect(el.querySelector(".lu-links")).not.toBeNull();
    // The expired badge, the proposed one, the confidence.
    expect(el.querySelectorAll(".lu-badge").length).toBeGreaterThan(1);
    expect(untranslated()).toEqual([]);
  });

  it("TestPseudo_MeaningView", async () => {
    const el = await mountPseudo();
    const meaning = el.querySelector<HTMLButtonElement>(".lu-switch button:nth-child(2)");
    expect(meaning?.disabled).toBe(false);
    await click(meaning);
    expect(el.querySelector(".lu-field input[type=checkbox]")).not.toBeNull();
    expect(untranslated()).toEqual([]);
  });

  it("TestPseudo_TooltipsForAStarAndAFormation", async () => {
    const el = await mountPseudo();
    await act(async () => scene.cb!.onHover(0, 5, 5));
    expect(el.querySelector(".lu-tooltip")).not.toBeNull();
    expect(untranslated()).toEqual([]);
    // A formation (the /kb directory): the stars after the 5 chunks.
    await act(async () => scene.cb!.onHover(6, 5, 5));
    expect(el.querySelector(".lu-tooltip strong")?.textContent).toBe("/kb");
    expect(untranslated()).toEqual([]);
  });

  it("TestPseudo_RejectReasonForm", async () => {
    const el = await mountPseudo();
    await click(buttonTitled(el, /Ŕéĵéçţ/));
    expect(el.querySelector(".lu-link__reason")).not.toBeNull();
    expect(untranslated()).toEqual([]);
  });

  it("TestPseudo_NewLinkHintAndDialog", async () => {
    const el = await mountPseudo();
    await act(async () => scene.cb!.onPick(0, false));
    await settle();
    const link = [...el.querySelectorAll<HTMLButtonElement>(".lu-toolbar button")].find((b) =>
      b.textContent?.includes("ļíñķ"),
    );
    await click(link);
    expect(el.querySelector(".lu-hint")).not.toBeNull();
    expect(untranslated()).toEqual([]);
    await act(async () => scene.cb!.onPick(2, false));
    await settle();
    expect(el.querySelector(".lu-dialog")).not.toBeNull();
    expect(untranslated()).toEqual([]);
    // The assert mode words the submit button differently.
    await click(el.querySelectorAll<HTMLInputElement>(".lu-dialog input[type=radio]")[1]);
    expect(untranslated()).toEqual([]);
  });

  it("TestPseudo_SavedViewsMenu", async () => {
    const el = await mountPseudo({ listViews: () => new Promise(() => {}) });
    await click(el.querySelector(".lu-views > button"));
    expect(el.querySelector(".lu-views__empty")).not.toBeNull(); // loading…
    expect(untranslated()).toEqual([]);
    act(() => root?.unmount());
    const full = await mountPseudo();
    await click(full.querySelector(".lu-views > button"));
    expect(full.querySelector(".lu-views__open")).not.toBeNull();
    expect(untranslated()).toEqual([]);
    act(() => root?.unmount());
    const none = await mountPseudo({ listViews: vi.fn().mockResolvedValue([]) });
    await click(none.querySelector(".lu-views > button"));
    expect(none.querySelector(".lu-views__empty")).not.toBeNull();
    expect(untranslated()).toEqual([]);
  });

  it("TestPseudo_SearchModesAndResults", async () => {
    const el = await mountPseudo({
      search: vi.fn().mockResolvedValue({ hits: [{ chunk_id: "A1", score: 0.5 }, { chunk_id: "Z9", score: 0.25, title: "Doc Z" }] }),
    });
    const input = el.querySelector<HTMLInputElement>(".lu-search input[type=search]")!;
    await typeInto(input, "Chunk");
    expect(el.querySelectorAll(".lu-result").length).toBeGreaterThan(0);
    expect(untranslated()).toEqual([]);
    const mode = el.querySelector<HTMLSelectElement>(".lu-search select")!;
    for (const v of ["content", "memory"]) {
      await act(async () => {
        mode.value = v;
        mode.dispatchEvent(new Event("change", { bubbles: true }));
      });
      await settle();
      expect(untranslated()).toEqual([]);
    }
    await act(async () => {
      mode.value = "content";
      mode.dispatchEvent(new Event("change", { bubbles: true }));
    });
    await click(el.querySelector(".lu-search button[type=submit]"));
    expect(el.querySelector(".lu-result-score")).not.toBeNull();
    expect(untranslated()).toEqual([]);
  });

  it("TestPseudo_LoadingFailedEmptyAndNoWebgl", async () => {
    await mountPseudo({ graphSnapshot: () => new Promise(() => {}) });
    expect(untranslated()).toEqual([]);
    act(() => root?.unmount());
    const failed = await mountPseudo({ graphSnapshot: vi.fn().mockRejectedValue(new Error("boom")) });
    expect(failed.querySelector(".lu-notice--error")).not.toBeNull();
    expect(untranslated()).toEqual([]);
    act(() => root?.unmount());
    const empty = { ...sky(), page: { documents: 0 }, documents: undefined, chunks: undefined, edges: undefined };
    const none = await mountPseudo({ graphSnapshot: vi.fn().mockResolvedValue(empty) });
    expect(none.querySelector(".lu-notice")).not.toBeNull();
    expect(untranslated()).toEqual([]);
    act(() => root?.unmount());
    scene.fail = true;
    const nogl = await mountPseudo();
    expect(nogl.querySelector(".lu-notice")?.textContent).toContain("gl-off");
    expect(untranslated()).toEqual([]);
  });

  it("TestPseudo_SceneGetsItsWordsAndCounts", async () => {
    await mountPseudo();
    expect(scene.text?.query).toMatch(/^\[ǫúéŕý/);
  });
});

describe("Ukrainian", () => {
  it("TestUk_SmokeToolbarStatusAndScene", async () => {
    const el = await render(
      <UniverseNavigator dataLayer={data()} scope="user" locale="uk" catalogs={[uk]} selection={{ documentId: "A" }} />,
    );
    expect(el.textContent).toContain(ukMessages["toolbar.structure"]);
    expect(el.querySelector(".lu-status")?.textContent).toBe("3 документи · 5 фрагментів · зв’язки обмежено");
    expect(el.querySelector(".lu-links__head")?.textContent).toContain("Зв’язки");
    expect(scene.text?.query).toBe("запит");
    expect(scene.text?.count(12345)).toMatch(/^12\s345$/);
  });
});

describe("English stays as it was", () => {
  it("TestEnglish_StatusLineAndLinkTitles", async () => {
    const el = await render(<UniverseNavigator dataLayer={data()} scope="user" selection={{ documentId: "A" }} />);
    expect(el.querySelector(".lu-status")?.textContent).toBe("3 documents · 5 chunks · links capped");
    expect(el.querySelector(".lu-links")?.textContent).toContain("80%");
    expect(scene.text?.query).toBe("query");
  });

  it("TestLinkRows_TitlesAnEndNotLoadedInEnglishByDefault", () => {
    const m = emptyModel();
    const s = sky();
    s.edges!.external = [{ idx: -1, id: "Z9", document_id: "Z" }];
    s.edges!.to_idx[0] = -1;
    addPage(m, s);
    const rows = linkRows(m, m.edges, new Set([1]), Date.now());
    const titles = [...rows.values()].flat().map((r) => r.otherTitle);
    expect(titles).toContain("Z9 (in a document not loaded)");
  });
});
