// @vitest-environment jsdom
// Both editors in the pseudo-locale: the structured toolbar, the YAML note and
// the problem line, and CodeMirror's own text (the search panel, the
// diagnostics panel, the fold gutter and a folded range) fed from our catalog
// through its phrase table. Text left in plain English skipped the catalog.
// Plus each root's lang, a Ukrainian smoke and a locale change.
import { act, createElement } from "react";
import { createRoot, type Root } from "react-dom/client";
import { EditorView } from "@codemirror/view";
import { openSearchPanel } from "@codemirror/search";
import { openLintPanel } from "@codemirror/lint";
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import { pseudoBundle } from "@loomcycle/i18n";
import { findUntranslatedText } from "@loomcycle/i18n/testing";
import { CodeEditor, type CodeEditorLocale, type CodeEditorProps } from "./CodeEditor";
import { StructuredEditor, type StructuredEditorProps } from "./StructuredEditor";
import { NAMESPACE, en } from "./i18n/en";
import uk from "./locales/uk";
import ru from "./locales/ru";
import { parseJson, parseYaml } from "./structured";

// CodeMirror measures text through Range geometry, which jsdom does not
// implement; empty geometry is enough to mount it.
beforeAll(() => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  const empty = () => ({ length: 0, item: () => null, [Symbol.iterator]: [][Symbol.iterator] }) as unknown as DOMRectList;
  Range.prototype.getClientRects ??= empty;
  Range.prototype.getBoundingClientRect ??= () => new DOMRect(0, 0, 0, 0);
});

let root: Root | null = null;
let host: HTMLElement | null = null;
afterEach(() => {
  act(() => root?.unmount());
  host?.remove();
  root = null;
  host = null;
});

async function mount<P extends object>(type: (p: P) => unknown, props: P): Promise<EditorView> {
  host ??= document.body.appendChild(document.createElement("div"));
  root ??= createRoot(host);
  await act(async () => root!.render(createElement(type as never, props)));
  await vi.waitFor(() => expect(host!.querySelector(".cm-content")).not.toBeNull());
  return EditorView.findFromDOM(host!.querySelector(".cm-editor") as HTMLElement)!;
}

function pseudo(): CodeEditorLocale {
  return { locale: "en-XA", catalogs: [pseudoBundle(NAMESPACE, en)] };
}

// The format buttons name formats (kept in English); the rest is the editor's
// own text in the fixtures below.
const ALLOW: ReadonlyArray<string | RegExp> = ["JSON", "YAML", "ok", "bad", "Bad value"];

function untranslated(): string[] {
  return findUntranslatedText(document.body, { allow: ALLOW });
}

const FOLDABLE = '{\n  "ok": {\n    "ok": 1\n  }\n}';

describe("code-editor i18n", () => {
  it("TestCodeEditor_RootsCarryLangOnlyWhenGivenALocale", async () => {
    await mount(CodeEditor, { value: "", onChange: () => {}, locale: "uk", catalogs: [uk] } as CodeEditorProps);
    expect(host!.querySelector(".loomcycle-code-editor")!.getAttribute("lang")).toBe("uk");
    await mount(CodeEditor, { value: "", onChange: () => {} } as CodeEditorProps);
    expect(host!.querySelector(".loomcycle-code-editor")!.hasAttribute("lang")).toBe(false);
    await mount(StructuredEditor, { value: "{}", onChange: () => {}, locale: "ru", catalogs: [ru] } as StructuredEditorProps);
    expect(host!.querySelector(".loomcycle-structured-editor")!.getAttribute("lang")).toBe("ru");
    // The inner CodeEditor inherits the language and names none of its own.
    expect(host!.querySelector(".loomcycle-code-editor")!.hasAttribute("lang")).toBe(false);
    await mount(StructuredEditor, { value: "{}", onChange: () => {} } as StructuredEditorProps);
    expect(host!.querySelector(".loomcycle-structured-editor")!.hasAttribute("lang")).toBe(false);
  });

  it("TestStructuredEditor_ToolbarNoteAndProblemLineAreTranslated", async () => {
    // YAML with an alias: our own parse rule, shown in the problem line.
    const view = await mount(StructuredEditor, {
      value: '{"ok": 1}',
      onChange: () => {},
      defaultFormat: "yaml",
      ...pseudo(),
    } as StructuredEditorProps);
    expect(host!.querySelector(".lc-ce-note")).not.toBeNull();
    act(() => view.dispatch({ changes: { from: 0, to: view.state.doc.length, insert: "ok: &a 1\nbad: *a\n" } }));
    expect(host!.querySelector(".lc-ce-error")).not.toBeNull();
    expect(untranslated()).toEqual([]);
    // Switching format from text that does not parse is refused, with a reason.
    await act(async () => (host!.querySelectorAll(".lc-ce-format")[1] as HTMLElement).click());
    expect(host!.querySelector(".lc-ce-error")!.textContent).toMatch(/^\[Ƒíẋ/);
    expect(untranslated()).toEqual([]);
  });

  it("TestCodeEditor_CodeMirrorPanelsAndFoldingAreTranslated", async () => {
    const view = await mount(CodeEditor, {
      value: FOLDABLE,
      onChange: () => {},
      language: "json",
      foldAt: 2,
      diagnostics: [{ from: 0, to: 1, severity: "error", message: "Bad value" }],
      ...pseudo(),
    } as CodeEditorProps);
    act(() => {
      openSearchPanel(view);
      openLintPanel(view);
    });
    expect(host!.querySelector(".cm-search")).not.toBeNull();
    expect(host!.querySelector(".cm-panel-lint")).not.toBeNull();
    expect(host!.querySelector(".cm-foldPlaceholder")).not.toBeNull();
    expect(view.state.phrase("Fold line")).not.toBe("Fold line");
    expect(untranslated()).toEqual([]);
  });

  it("TestCodeEditor_RendersCodeMirrorInUkrainianAndFollowsALocaleChange", async () => {
    const props = { value: FOLDABLE, onChange: () => {}, language: "json" } as CodeEditorProps;
    let view = await mount(CodeEditor, { ...props, locale: "uk", catalogs: [uk, ru] });
    expect(view.state.phrase("Find")).toBe("Знайти");
    expect(view.state.phrase("replaced $ matches", 3)).toBe("замінено збігів: 3");
    act(() => openSearchPanel(view));
    expect(host!.querySelector<HTMLInputElement>(".cm-search input[name=search]")!.placeholder).toBe("Знайти");
    view = await mount(CodeEditor, { ...props, locale: "ru", catalogs: [uk, ru] });
    expect(view.state.phrase("Find")).toBe("Найти");
    // English: CodeMirror's own phrases, unchanged.
    view = await mount(CodeEditor, props);
    expect(view.state.phrase("Find")).toBe("Find");
  });

  it("TestStructuredEditor_RendersParseErrorsInUkrainian", async () => {
    const view = await mount(StructuredEditor, {
      value: '{"ok": 1}',
      onChange: () => {},
      defaultFormat: "yaml",
      locale: "uk",
      catalogs: [uk],
    } as StructuredEditorProps);
    act(() => view.dispatch({ changes: { from: 0, to: view.state.doc.length, insert: "ok: !!binary aGk=\n" } }));
    expect(host!.querySelector(".lc-ce-error")!.textContent).toBe("рядок 1, стовпець 14: Теги (!!binary) не допускаються.");
  });

  it("TestParseErrors_CarryTheirCatalogKeyAndKeepTheEnglish", () => {
    const tag = parseYaml("ok: !!binary aGk=\n");
    expect(tag.ok).toBe(false);
    if (!tag.ok) {
      expect(tag.error.message).toBe("Tags (!!binary) are not allowed.");
      expect(tag.error.messageKey).toBe("parse.tag");
      expect(tag.error.messageVars).toEqual({ tag: "!!binary" });
    }
    const root = parseJson("[1]");
    if (!root.ok) expect([root.error.message, root.error.messageKey]).toEqual(["The root must be an object.", "parse.rootObject"]);
    // A syntax error is worded by the parser and has no key.
    const syntax = parseJson("{");
    if (!syntax.ok) expect(syntax.error.messageKey).toBeUndefined();
  });
});
